package main

// api.go — HTTP client for all Polymarket API interactions.
// Uses stdlib net/http only. Each method is self-contained with its own
// context-based timeout so callers can cancel individual requests.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	httpTimeout    = 10 * time.Second
	maxRetries     = 3
	baseRetryDelay = 500 * time.Millisecond
	userAgent      = "polytracker/1.0"
	shortIDLen     = 16
)

// errNonRetryable wraps responses that should fail immediately (4xx) rather
// than being retried, so getJSON's retry loop can branch on classification
// instead of re-inspecting status codes.
var errNonRetryable = errors.New("non-retryable response")

// maxRetryAfter caps how long we'll honor a server's Retry-After hint, so a
// hostile or buggy header can't park a whole poll cycle for minutes.
const maxRetryAfter = 10 * time.Second

// retryAfterError carries the server's Retry-After delay on a 429 so getJSON's
// backoff can wait exactly as long as asked instead of guessing.
type retryAfterError struct{ delay time.Duration }

func (e *retryAfterError) Error() string {
	return fmt.Sprintf("rate limited, retry after %s", e.delay)
}

// parseRetryAfter reads a Retry-After header value (delta-seconds or HTTP-date)
// into a duration. Returns 0 when absent/unparseable so callers fall back to
// exponential backoff. The result is clamped to maxRetryAfter.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	var d time.Duration
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		d = time.Duration(secs) * time.Second
	} else if t, err := http.ParseTime(v); err == nil {
		d = time.Until(t)
	}
	if d < 0 {
		return 0
	}
	if d > maxRetryAfter {
		return maxRetryAfter
	}
	return d
}

// shortID truncates an identifier for log/error messages without risking an
// out-of-range slice on short or malformed IDs.
func shortID(s string) string {
	if len(s) <= shortIDLen {
		return s
	}
	return s[:shortIDLen]
}

// Client wraps an HTTP client with Polymarket API base URLs and a rate limiter.
type Client struct {
	http     *http.Client
	gammaURL string
	dataURL  string
	clobURL  string
	ticker   *time.Ticker
	limiter  <-chan time.Time
}

// NewClient creates a Client from the provided config.
func NewClient(cfg *Config) *Client {
	var ticker *time.Ticker
	var limiter <-chan time.Time
	if cfg.RateLimitRPS > 0 {
		interval := time.Second / time.Duration(cfg.RateLimitRPS)
		ticker = time.NewTicker(interval)
		limiter = ticker.C
	}

	return &Client{
		http: &http.Client{
			Timeout: httpTimeout,
			// Don't follow redirects — API shouldn't redirect.
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		gammaURL: cfg.GammaBaseURL,
		dataURL:  cfg.DataBaseURL,
		clobURL:  cfg.CLOBBaseURL,
		ticker:   ticker,
		limiter:  limiter,
	}
}

// Close releases the rate-limiter ticker. Safe to call when no limiter is set.
func (c *Client) Close() {
	if c.ticker != nil {
		c.ticker.Stop()
	}
}

// ---------------------------------------------------------------------------
// Gamma API
// ---------------------------------------------------------------------------

// FetchActiveMarkets retrieves all active, order-book-enabled markets.
// Paginates until exhausted or maxMarkets is reached.
func (c *Client) FetchActiveMarkets(ctx context.Context, maxMarkets int) ([]Market, error) {
	var allMarkets []Market
	limit := 100
	offset := 0

	for {
		params := url.Values{
			"active":          {"true"},
			"closed":          {"false"},
			"enableOrderBook": {"true"},
			// Most-traded first. Gamma's default order is id ascending, i.e. the
			// oldest (mostly long-dated, quiet) markets, so a capped pull would
			// watch markets that almost never see a whale trade.
			"order":     {"volume24hr"},
			"ascending": {"false"},
			"limit":     {strconv.Itoa(limit)},
			"offset":    {strconv.Itoa(offset)},
		}

		endpoint := fmt.Sprintf("%s/markets?%s", c.gammaURL, params.Encode())

		var page []Market
		if err := c.getJSON(ctx, endpoint, &page); err != nil {
			return allMarkets, fmt.Errorf("fetch markets page offset=%d: %w", offset, err)
		}

		for i := range page {
			page[i].ParseTokenIDs()
		}
		allMarkets = append(allMarkets, page...)

		// Stop conditions: empty page, or we've hit the cap.
		if len(page) < limit || len(allMarkets) >= maxMarkets {
			break
		}
		offset += limit
	}

	// Trim to cap if we overshot.
	if len(allMarkets) > maxMarkets {
		allMarkets = allMarkets[:maxMarkets]
	}
	return allMarkets, nil
}

// ---------------------------------------------------------------------------
// Data API (v2)
//
// Data API v1 was retired (HTTP 410). v2 differences that shape this code:
//   - every response is wrapped as {"data": [...], "pagination": {...}};
//   - paging is cursor-only: sending "offset" (or the old "market" param,
//     now "condition") returns HTTP 400;
//   - fields are snake_case and timestamps are epoch seconds;
//   - /v2/trades defaults to taker_only=true, limit max 1000.
// ---------------------------------------------------------------------------

const (
	dataPageLimit = 1000 // /v2/trades page max
	// positionsPageLimit is how many position rows to request per page.
	positionsPageLimit = 500
)

// maxPositionsPerStatus caps the rows pulled per status pass. Each status has
// its own cap so a huge non-closed set can never starve the CLOSED pass (or
// vice versa). Hitting a cap is reported as truncated. A var only so tests can
// shrink it.
var maxPositionsPerStatus = 2500

// positionStatuses are the /v2/positions statuses fetched for a full wallet
// view. CLOSED alone misses unredeemed losers and overstates skill. Live, the
// API's status filter is not strictly exclusive (OPEN, REDEEMABLE and
// REDEEMABLE_LOST all return the same non-closed rows), so results are deduped
// by token_id and a non-closed pass whose first page adds nothing new is
// treated as an alias and abandoned early.
var positionStatuses = []string{"OPEN", "REDEEMABLE", "REDEEMABLE_LOST", "CLOSED"}

// pageInfo is the v2 pagination envelope. NextCursor is null on the last page.
type pageInfo struct {
	HasMore    bool    `json:"has_more"`
	NextCursor *string `json:"next_cursor"`
}

// pagedResponse is the v2 {data, pagination} wrapper.
type pagedResponse[T any] struct {
	Data       []T      `json:"data"`
	Pagination pageInfo `json:"pagination"`
}

// fetchPage GETs one v2 page and returns its rows plus the next cursor ("" when
// there are no more pages). params must not contain "offset".
func fetchPage[T any](ctx context.Context, c *Client, path string, params url.Values, cursor string) ([]T, string, error) {
	q := url.Values{}
	for k, v := range params {
		q[k] = v
	}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	endpoint := fmt.Sprintf("%s%s?%s", c.dataURL, path, q.Encode())

	var resp pagedResponse[T]
	if err := c.getJSON(ctx, endpoint, &resp); err != nil {
		return nil, "", err
	}
	next := ""
	if resp.Pagination.NextCursor != nil {
		next = *resp.Pagination.NextCursor
	}
	return resp.Data, next, nil
}

// fetchPaged follows next_cursor until it is null or maxItems rows are held.
// truncated reports that more data existed beyond the cap. On error the rows
// gathered so far are returned alongside it.
func fetchPaged[T any](ctx context.Context, c *Client, path string, params url.Values, maxItems int) (rows []T, truncated bool, err error) {
	cursor := ""
	for {
		page, next, err := fetchPage[T](ctx, c, path, params, cursor)
		if err != nil {
			return rows, false, err
		}
		rows = append(rows, page...)
		if len(rows) >= maxItems {
			if len(rows) > maxItems || next != "" {
				truncated = true
			}
			return rows[:min(len(rows), maxItems)], truncated, nil
		}
		if next == "" || len(page) == 0 {
			return rows, false, nil
		}
		cursor = next
	}
}

// FetchTrades retrieves one page of recent trades for a market by condition ID.
// taker_only=true: with false, every trade also returns one row per resting
// (maker) leg under the same transaction hash, so a market maker on the other
// side of a whale's trade would be flagged as the whale.
func (c *Client) FetchTrades(ctx context.Context, conditionID string, limit int) ([]Trade, error) {
	params := url.Values{
		"condition":  {conditionID},
		"limit":      {strconv.Itoa(min(limit, dataPageLimit))},
		"taker_only": {"true"},
	}
	trades, _, err := fetchPage[Trade](ctx, c, "/v2/trades", params, "")
	if err != nil {
		return nil, fmt.Errorf("fetch trades for %s: %w", shortID(conditionID), err)
	}
	return trades, nil
}

// FetchOpenInterest returns the OI value (USD) for a single market.
// Returns 0 if the market has no OI data.
func (c *Client) FetchOpenInterest(ctx context.Context, conditionID string) (float64, error) {
	params := url.Values{"condition": {conditionID}}
	results, _, err := fetchPage[OpenInterest](ctx, c, "/v2/oi", params, "")
	if err != nil {
		return 0, fmt.Errorf("fetch OI for %s: %w", shortID(conditionID), err)
	}
	if len(results) == 0 {
		return 0, nil
	}
	return results[0].Value, nil
}

// FetchHolders returns the top holders for a market.
func (c *Client) FetchHolders(ctx context.Context, conditionID string, limit int) ([]HolderGroup, error) {
	if limit > 20 {
		limit = 20 // API cap
	}
	params := url.Values{
		"condition": {conditionID},
		"limit":     {strconv.Itoa(limit)},
	}
	groups, _, err := fetchPage[HolderGroup](ctx, c, "/v2/holders", params, "")
	if err != nil {
		return nil, fmt.Errorf("fetch holders for %s: %w", shortID(conditionID), err)
	}
	return groups, nil
}

// FetchPositions returns a wallet's open token positions for a single market.
// The condition filter keeps the payload to the one (or two) outcome tokens
// rather than the wallet's entire book.
func (c *Client) FetchPositions(ctx context.Context, walletAddress, conditionID string) ([]Position, error) {
	params := url.Values{
		"user":      {walletAddress},
		"condition": {conditionID},
		"status":    {"OPEN"},
	}
	positions, _, err := fetchPage[Position](ctx, c, "/v2/positions", params, "")
	if err != nil {
		return nil, fmt.Errorf("fetch positions for %s: %w", shortID(walletAddress), err)
	}
	return positions, nil
}

// FetchAllPositions returns every position for a wallet across all markets,
// including resolved/closed ones. See FetchAllPositionsCapped for truncation.
func (c *Client) FetchAllPositions(ctx context.Context, walletAddress string) ([]Position, error) {
	positions, _, err := c.FetchAllPositionsCapped(ctx, walletAddress)
	return positions, err
}

// FetchAllPositionsCapped fetches OPEN, REDEEMABLE, REDEEMABLE_LOST and CLOSED
// positions (one cursor-paged pass per status, each with its own row cap) and
// dedupes by token_id. Rows are requested newest activity first: the API's
// default order is realized P&L descending, so a capped pull would otherwise
// keep a wallet's best trades and overstate its skill. truncated is true when a
// per-status cap stopped a pass early; callers judge the (recent) history they
// got but flag it as partial.
func (c *Client) FetchAllPositionsCapped(ctx context.Context, walletAddress string) (all []Position, truncated bool, err error) {
	seen := make(map[string]struct{})
	for _, status := range positionStatuses {
		params := url.Values{
			"user":           {walletAddress},
			"status":         {status},
			"limit":          {strconv.Itoa(positionsPageLimit)},
			"sort_by":        {"TIMESTAMP"},
			"sort_direction": {"DESC"},
		}
		rows, trunc, err := fetchPositionsPass(ctx, c, params, status != "CLOSED", seen)
		if err != nil {
			return all, truncated, fmt.Errorf("fetch %s positions for %s: %w", status, shortID(walletAddress), err)
		}
		if trunc {
			truncated = true
		}
		all = append(all, rows...)
	}
	return all, truncated, nil
}

// fetchPositionsPass pages one status, appending only token IDs not yet in
// seen (which it updates). When abandonIfAlias is set and the first page adds
// nothing new, the status is an alias of one already fetched and paging stops.
func fetchPositionsPass(ctx context.Context, c *Client, params url.Values, abandonIfAlias bool, seen map[string]struct{}) (fresh []Position, truncated bool, err error) {
	cursor, pulled := "", 0
	for page := 0; ; page++ {
		rows, next, err := fetchPage[Position](ctx, c, "/v2/positions", params, cursor)
		if err != nil {
			return fresh, false, err
		}
		added := 0
		for _, p := range rows {
			if _, dup := seen[p.TokenID]; dup {
				continue
			}
			seen[p.TokenID] = struct{}{}
			fresh = append(fresh, p)
			added++
		}
		if page == 0 && abandonIfAlias && len(rows) > 0 && added == 0 {
			return fresh, false, nil
		}
		pulled += len(rows)
		if next == "" || len(rows) == 0 {
			return fresh, false, nil
		}
		if pulled >= maxPositionsPerStatus {
			return fresh, true, nil
		}
		cursor = next
	}
}

// FetchUserTrades returns one page of a wallet's trades (newest first) and the
// cursor for the next page ("" when exhausted). Pass cursor "" for the first
// page. takerOnly=false includes resting (maker) fills.
func (c *Client) FetchUserTrades(ctx context.Context, walletAddress string, limit int, cursor string, takerOnly bool) ([]Trade, string, error) {
	params := url.Values{
		"user":       {walletAddress},
		"limit":      {strconv.Itoa(min(limit, dataPageLimit))},
		"taker_only": {strconv.FormatBool(takerOnly)},
	}
	trades, next, err := fetchPage[Trade](ctx, c, "/v2/trades", params, cursor)
	if err != nil {
		return nil, "", fmt.Errorf("fetch trades for user %s: %w", shortID(walletAddress), err)
	}
	return trades, next, nil
}

// FetchUserTradesSince pages a wallet's trades newest-first until it reaches
// trades older than since (epoch seconds, 0 = no lower bound) or maxTrades
// rows are held. truncated reports that the row cap, not the time bound,
// ended the fetch.
func (c *Client) FetchUserTradesSince(ctx context.Context, walletAddress string, takerOnly bool, since int64, maxTrades int) (trades []Trade, truncated bool, err error) {
	cursor := ""
	for {
		page, next, err := c.FetchUserTrades(ctx, walletAddress, dataPageLimit, cursor, takerOnly)
		if err != nil {
			return nil, false, err
		}
		reachedBound := false
		for _, t := range page {
			if since > 0 && t.Timestamp < since {
				reachedBound = true
				break
			}
			trades = append(trades, t)
		}
		if reachedBound || next == "" || len(page) == 0 {
			return trades, false, nil
		}
		if len(trades) >= maxTrades {
			return trades[:maxTrades], true, nil
		}
		cursor = next
	}
}

// Activity is one /v2/activity row. Only the fields sharp evaluation needs.
type Activity struct {
	Type      string  `json:"type"`
	USDCSize  float64 `json:"usdc_size"`
	Timestamp int64   `json:"timestamp"`
}

// FetchRebateActivity returns a wallet's MAKER_REBATE, TAKER_REBATE and REWARD
// rows, capped at maxRows (truncated reports the cap was hit).
func (c *Client) FetchRebateActivity(ctx context.Context, walletAddress string, maxRows int) ([]Activity, bool, error) {
	params := url.Values{
		"user":  {walletAddress},
		"type":  {"MAKER_REBATE,TAKER_REBATE,REWARD"},
		"limit": {strconv.Itoa(positionsPageLimit)},
	}
	rows, trunc, err := fetchPaged[Activity](ctx, c, "/v2/activity", params, maxRows)
	if err != nil {
		return nil, false, fmt.Errorf("fetch rebate activity for %s: %w", shortID(walletAddress), err)
	}
	return rows, trunc, nil
}

// ---------------------------------------------------------------------------
// CLOB API
// ---------------------------------------------------------------------------

// FetchMidpoint returns the current midpoint price for a token as a float.
func (c *Client) FetchMidpoint(ctx context.Context, tokenID string) (float64, error) {
	params := url.Values{
		"token_id": {tokenID},
	}
	endpoint := fmt.Sprintf("%s/midpoint?%s", c.clobURL, params.Encode())

	var resp MidpointResponse
	if err := c.getJSON(ctx, endpoint, &resp); err != nil {
		return 0, fmt.Errorf("fetch midpoint: %w", err)
	}

	price, err := strconv.ParseFloat(resp.MidPrice, 64)
	if err != nil {
		return 0, fmt.Errorf("parse midpoint %q: %w", resp.MidPrice, err)
	}
	return price, nil
}

// FetchOrderBook returns the full order book for a token.
func (c *Client) FetchOrderBook(ctx context.Context, tokenID string) (*OrderBook, error) {
	params := url.Values{
		"token_id": {tokenID},
	}
	endpoint := fmt.Sprintf("%s/book?%s", c.clobURL, params.Encode())

	var book OrderBook
	if err := c.getJSON(ctx, endpoint, &book); err != nil {
		return nil, fmt.Errorf("fetch book: %w", err)
	}
	return &book, nil
}

// FetchMarketByConditionID retrieves a single market from the CLOB API by its condition ID.
func (c *Client) FetchMarketByConditionID(ctx context.Context, conditionID string) (*Market, error) {
	endpoint := fmt.Sprintf("%s/markets/%s", c.clobURL, conditionID)

	var cm ClobMarket
	if err := c.getJSON(ctx, endpoint, &cm); err != nil {
		return nil, fmt.Errorf("fetch clob market by condition ID %s: %w", shortID(conditionID), err)
	}

	return cm.ToMarket(), nil
}

// ---------------------------------------------------------------------------
// HTTP helper with retry
// ---------------------------------------------------------------------------

// getJSON performs a GET request, decodes the JSON response into dest,
// and retries transient failures with exponential backoff. Non-retryable
// outcomes (4xx, decode errors) are wrapped with errNonRetryable and returned
// immediately.
func (c *Client) getJSON(ctx context.Context, rawURL string, dest any) error {
	var lastErr error

	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			// Exponential backoff: 500ms, 1s, 2s — unless the server sent a
			// Retry-After on a 429, in which case honor that instead.
			delay := time.Duration(float64(baseRetryDelay) * math.Pow(2, float64(attempt-1)))
			var ra *retryAfterError
			if errors.As(lastErr, &ra) && ra.delay > 0 {
				delay = ra.delay
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			slog.Debug("retrying request", "url", rawURL, "attempt", attempt)
		}

		if c.limiter != nil {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-c.limiter:
			}
		}

		err := c.doRequest(ctx, rawURL, dest)
		if err == nil {
			return nil
		}
		// Stop immediately on non-retryable responses and cancellation.
		if errors.Is(err, errNonRetryable) || ctx.Err() != nil {
			return err
		}
		lastErr = err
	}

	return fmt.Errorf("exhausted retries for %s: %w", rawURL, lastErr)
}

// doRequest performs a single GET attempt with its own per-request timeout
// and decodes a 200 response into dest.
func (c *Client) doRequest(ctx context.Context, rawURL string, dest any) error {
	reqCtx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		// DNS resolution failures are permanent for this host — retrying with
		// backoff just wastes time and floods logs during an outage. Classify
		// them as non-retryable so getJSON fails fast. Connection refused /
		// timeouts are left retryable (server may be restarting).
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) {
			return fmt.Errorf("http do: %w: %w", err, errNonRetryable)
		}
		return fmt.Errorf("http do: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read body: %w", err)
	}

	// Rate limited: retryable, and carry the server's Retry-After hint so the
	// backoff waits exactly as long as requested.
	if resp.StatusCode == http.StatusTooManyRequests {
		if d := parseRetryAfter(resp.Header.Get("Retry-After")); d > 0 {
			return fmt.Errorf("HTTP 429 from %s: %w", rawURL, &retryAfterError{d})
		}
		return fmt.Errorf("HTTP 429 from %s", rawURL)
	}
	// Other server errors are retryable with plain backoff.
	if resp.StatusCode >= 500 {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, rawURL)
	}
	// Other non-200s are client errors — fail fast.
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d from %s: %s: %w",
			resp.StatusCode, rawURL, string(body[:min(len(body), 200)]), errNonRetryable)
	}

	if err := json.Unmarshal(body, dest); err != nil {
		return fmt.Errorf("decode JSON from %s: %w: %w", rawURL, err, errNonRetryable)
	}
	return nil
}

// PricePoint is one /v2/prices-history sample.
type PricePoint struct {
	Timestamp int64   `json:"timestamp"`
	Price     float64 `json:"price"`
}

// FetchPriceHistory returns price samples for an outcome token between start
// and end (epoch seconds; the API allows at most a 15-day range).
func (c *Client) FetchPriceHistory(ctx context.Context, tokenID string, start, end int64) ([]PricePoint, error) {
	params := url.Values{
		"token_id": {tokenID},
		"start":    {strconv.FormatInt(start, 10)},
		"end":      {strconv.FormatInt(end, 10)},
	}
	pts, _, err := fetchPage[PricePoint](ctx, c, "/v2/prices-history", params, "")
	if err != nil {
		return nil, fmt.Errorf("fetch price history for %s: %w", shortID(tokenID), err)
	}
	return pts, nil
}
