package main

// gamma.go — batched Gamma market lookups used to decide which of a wallet's
// markets have resolved, what each outcome token settled at, when the market
// closed, and which category tags it carries. One request covers up to 100
// markets, which is far cheaper on the rate limit than one CLOB call each.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
)

// gammaBatchSize is Gamma's condition_ids cap per request.
const gammaBatchSize = 100

// GammaTag is a category tag attached to a market (include_tag=true).
type GammaTag struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Slug  string `json:"slug"`
}

// GammaMarket is the subset of a Gamma /markets row needed to judge a wallet.
// outcomePrices and clobTokenIds arrive as JSON-encoded strings.
type GammaMarket struct {
	ConditionID      string     `json:"conditionId"`
	Question         string     `json:"question"`
	Slug             string     `json:"slug"`
	Closed           bool       `json:"closed"`
	ClosedTimeRaw    string     `json:"closedTime"`
	EndDateRaw       string     `json:"endDate"`
	OutcomePricesRaw string     `json:"outcomePrices"`
	OutcomesRaw      string     `json:"outcomes"`
	ClobTokenIDsRaw  string     `json:"clobTokenIds"`
	Tags             []GammaTag `json:"tags"`
	LiquidityNum     float64    `json:"liquidityNum"`
}

// parseGammaTime accepts the timestamp layouts Gamma emits: RFC 3339,
// "2006-01-02 15:04:05+00" (with optional fractional seconds) and date-only.
func parseGammaTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999-07",
		"2006-01-02 15:04:05-07",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02",
	}
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// CloseTime is when the market stopped trading: closedTime, falling back to
// endDate. Zero when neither parses.
func (m *GammaMarket) CloseTime() time.Time {
	if t := parseGammaTime(m.ClosedTimeRaw); !t.IsZero() {
		return t
	}
	return parseGammaTime(m.EndDateRaw)
}

// TokenOutcomes maps each outcome token ID to its settlement price. ok is
// false when the prices are missing or inconsistent with the token list.
func (m *GammaMarket) TokenOutcomes() (map[string]float64, bool) {
	var tokens, prices []string
	if json.Unmarshal([]byte(m.ClobTokenIDsRaw), &tokens) != nil ||
		json.Unmarshal([]byte(m.OutcomePricesRaw), &prices) != nil ||
		len(tokens) == 0 || len(tokens) != len(prices) {
		return nil, false
	}
	out := make(map[string]float64, len(tokens))
	for i, tok := range tokens {
		var p float64
		if _, err := fmt.Sscanf(prices[i], "%g", &p); err != nil {
			return nil, false
		}
		out[tok] = p
	}
	return out, true
}

// TokenForOutcome returns the outcome token ID whose outcome name matches
// name (case-insensitive), using the parallel outcomes/clobTokenIds arrays.
func (m *GammaMarket) TokenForOutcome(name string) (string, bool) {
	var tokens, outcomes []string
	if json.Unmarshal([]byte(m.ClobTokenIDsRaw), &tokens) != nil ||
		json.Unmarshal([]byte(m.OutcomesRaw), &outcomes) != nil ||
		len(tokens) != len(outcomes) {
		return "", false
	}
	for i, o := range outcomes {
		if strings.EqualFold(strings.TrimSpace(o), strings.TrimSpace(name)) {
			return tokens[i], true
		}
	}
	return "", false
}

// Resolved reports whether the market has closed AND settled: every outcome
// price is 0 or 1, or all are equal (a 50/50 void). A closed market still
// showing live prices (e.g. 0.97/0.03) is not yet settled.
func (m *GammaMarket) Resolved() bool {
	if !m.Closed {
		return false
	}
	out, ok := m.TokenOutcomes()
	if !ok {
		return false
	}
	var first float64
	allEqual, binary := true, true
	i := 0
	for _, p := range out {
		if i == 0 {
			first = p
		} else if math.Abs(p-first) > 1e-9 {
			allEqual = false
		}
		if p > 1e-9 && math.Abs(p-1) > 1e-9 {
			binary = false
		}
		i++
	}
	return binary || allEqual
}

// FetchGammaMarkets looks up markets by condition ID in batches of 100, with
// closed=any (Gamma hides resolved markets by default) and tags included.
// Markets Gamma does not know are simply absent from the result. Any failed
// batch fails the whole call: callers decide whether partial data is usable.
func (c *Client) FetchGammaMarkets(ctx context.Context, conditionIDs []string) (map[string]GammaMarket, error) {
	out := make(map[string]GammaMarket, len(conditionIDs))
	for start := 0; start < len(conditionIDs); start += gammaBatchSize {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		end := min(start+gammaBatchSize, len(conditionIDs))
		params := url.Values{
			"condition_ids": conditionIDs[start:end],
			"closed":        {"any"},
			"include_tag":   {"true"},
			"limit":         {fmt.Sprint(gammaBatchSize)},
		}
		endpoint := fmt.Sprintf("%s/markets?%s", c.gammaURL, params.Encode())
		var rows []GammaMarket
		if err := c.getJSON(ctx, endpoint, &rows); err != nil {
			return out, fmt.Errorf("gamma markets batch at %d: %w", start, err)
		}
		for _, m := range rows {
			out[m.ConditionID] = m
		}
	}
	return out, nil
}
