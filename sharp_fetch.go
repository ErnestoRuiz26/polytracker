package main

// sharp_fetch.go — gathers the data the sharp filter needs for one wallet from
// the Data API v2 and Gamma, then hands it to EvaluateSharp. Any API error or
// unusable response fails the whole evaluation (the wallet is not saved); hitting
// a history cap does not — the wallet is judged on what was fetched and the
// result is flagged Truncated.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"
)

// maxPriceHistoryRange is the API's limit on a prices-history window.
const maxPriceHistoryRange = 15 * 24 * time.Hour

// buildSharpPositions joins wallet positions with their Gamma markets. A
// position whose market Gamma does not return, or whose token is not among the
// market's outcome tokens, is kept (its P&L still counts toward profit) but
// treated as unresolved.
func buildSharpPositions(positions []Position, markets map[string]GammaMarket) []SharpPosition {
	out := make([]SharpPosition, 0, len(positions))
	for _, p := range positions {
		sp := SharpPosition{
			TokenID:      p.TokenID,
			ConditionID:  p.ConditionID,
			Slug:         p.Slug,
			AvgPrice:     p.AvgPrice,
			Invested:     p.InvestedUSD(),
			PnL:          p.TotalPnL,
			FirstEntryAt: p.FirstEntryAt,
			LastEventAt:  p.LastEventAt,
		}
		if gm, ok := markets[p.ConditionID]; ok {
			sp.CloseTime = gm.CloseTime()
			for _, t := range gm.Tags {
				if label := strings.ToLower(strings.TrimSpace(t.Label)); label != "" {
					sp.Tags = append(sp.Tags, label)
				}
			}
			if gm.Resolved() {
				if outcomes, ok := gm.TokenOutcomes(); ok {
					if o, found := outcomes[p.TokenID]; found {
						sp.Resolved = true
						sp.Outcome = o
					}
				}
			}
		}
		out = append(out, sp)
	}
	return out
}

// alignTakerCount counts taker rows inside the all-fills window. When the
// all-fills fetch hit its row cap it only reaches back to its oldest row, so
// taker rows older than that are ignored to compare like with like.
func alignTakerCount(all, taker []Trade, allTruncated bool) int {
	if !allTruncated || len(all) == 0 {
		return len(taker)
	}
	oldest := all[len(all)-1].Timestamp
	n := 0
	for _, t := range taker {
		if t.Timestamp >= oldest {
			n++
		}
	}
	return n
}

// BuildSharpInputs fetches everything EvaluateSharp needs for a wallet.
func BuildSharpInputs(ctx context.Context, client *Client, cfg *Config, wallet string, now time.Time) (SharpInputs, error) {
	sc := cfg.Sharp
	in := SharpInputs{Now: now}

	positions, posTrunc, err := client.FetchAllPositionsCapped(ctx, wallet)
	if err != nil {
		return in, fmt.Errorf("positions: %w", err)
	}
	if len(positions) == 0 {
		return in, fmt.Errorf("positions: none returned for %s", shortID(wallet))
	}
	in.Truncated = posTrunc

	ids := uniqueConditionIDs(positions)
	markets, err := client.FetchGammaMarkets(ctx, ids)
	if err != nil {
		return in, fmt.Errorf("gamma markets: %w", err)
	}
	in.Positions = buildSharpPositions(positions, markets)

	// Fills over the lookback window, both with and without resting orders.
	lookback := max(sc.TradeLookbackDays, sc.InactiveDays)
	since := now.Add(-time.Duration(lookback) * 24 * time.Hour).Unix()
	all, allTrunc, err := client.FetchUserTradesSince(ctx, wallet, false, since, sc.MaxTradeRows)
	if err != nil {
		return in, fmt.Errorf("all fills: %w", err)
	}
	taker, takerTrunc, err := client.FetchUserTradesSince(ctx, wallet, true, since, sc.MaxTradeRows)
	if err != nil {
		return in, fmt.Errorf("taker fills: %w", err)
	}
	in.Fills = all
	in.TakerFills = alignTakerCount(all, taker, allTrunc)
	if len(all) > 0 {
		in.LastTradeAt = all[0].Timestamp
	}
	if allTrunc || takerTrunc {
		in.Truncated = true
	}

	rebates, rebTrunc, err := client.FetchRebateActivity(ctx, wallet, sc.MaxRebateRows)
	if err != nil {
		return in, fmt.Errorf("rebates: %w", err)
	}
	for _, r := range rebates {
		in.RebateUSD += r.USDCSize
	}
	if rebTrunc {
		in.Truncated = true
	}

	// CLV is a supporting signal: failures leave it unknown, never block.
	in.CLV, in.CLVKnown = fetchCLV(ctx, client, sc, in.Positions)
	return in, nil
}

// closingLinePrice picks the last sample at or before cutoff.
func closingLinePrice(pts []PricePoint, cutoff int64) (float64, bool) {
	best, found := PricePoint{}, false
	for _, p := range pts {
		if p.Timestamp <= cutoff && (!found || p.Timestamp > best.Timestamp) {
			best, found = p, true
		}
	}
	return best.Price, found
}

// fetchCLV prices a sample of the wallet's most recent counted entries against
// their closing line (the price CLVCutoffBeforeClose before the market closed).
// CLV = closing price - entry price: positive means the wallet beat the market.
func fetchCLV(ctx context.Context, client *Client, sc SharpConfig, ps []SharpPosition) ([]float64, bool) {
	es := countedEntries(sc, ps)
	sort.SliceStable(es, func(i, j int) bool { return closeUnix(es[i]) > closeUnix(es[j]) })
	if len(es) > sc.CLVSampleSize {
		es = es[:sc.CLVSampleSize]
	}
	var out []float64
	for _, e := range es {
		if ctx.Err() != nil {
			break
		}
		end := closeUnix(e) - int64(sc.CLVCutoffBeforeClose.Seconds())
		if end <= 0 {
			continue
		}
		start := end - int64(maxPriceHistoryRange.Seconds())
		pts, err := client.FetchPriceHistory(ctx, e.TokenID, start, end)
		if err != nil {
			continue
		}
		if price, ok := closingLinePrice(pts, end); ok {
			out = append(out, price-e.AvgPrice)
		}
	}
	return out, len(out) > 0
}

// EvaluateWalletSharp is the full pipeline: fetch, then judge.
func EvaluateWalletSharp(ctx context.Context, client *Client, cfg *Config, wallet string, now time.Time) (SharpResult, error) {
	in, err := BuildSharpInputs(ctx, client, cfg, wallet, now)
	if err != nil {
		return SharpResult{}, err
	}
	return EvaluateSharp(cfg.Sharp, in), nil
}
