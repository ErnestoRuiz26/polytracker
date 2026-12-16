package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// v2Server serves canned {data, pagination} pages and records every request's
// query, rejecting the params Data API v2 rejects (offset, market).
type v2Server struct {
	t       *testing.T
	mu      sync.Mutex
	queries []map[string]string
	handler func(path string, q map[string]string) (body string, status int)
	srv     *httptest.Server
}

func newV2Server(t *testing.T, h func(path string, q map[string]string) (string, int)) *v2Server {
	s := &v2Server{t: t, handler: h}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := map[string]string{}
		for k, v := range r.URL.Query() {
			q[k] = strings.Join(v, ",")
		}
		s.mu.Lock()
		s.queries = append(s.queries, q)
		s.mu.Unlock()
		if _, bad := q["offset"]; bad {
			http.Error(w, `{"error":"offset not supported"}`, http.StatusBadRequest)
			return
		}
		if _, bad := q["market"]; bad {
			http.Error(w, `{"error":"market not supported"}`, http.StatusBadRequest)
			return
		}
		body, status := h(r.URL.Path, q)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func page(rows string, next string) string {
	n := "null"
	if next != "" {
		n = fmt.Sprintf("%q", next)
	}
	return fmt.Sprintf(`{"data":[%s],"pagination":{"has_more":%v,"next_cursor":%s}}`, rows, next != "", n)
}

func TestFetchPositionsAllStatusesDedupedAndCursorPaged(t *testing.T) {
	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		if path != "/v2/positions" {
			return `{}`, 404
		}
		switch q["status"] {
		case "OPEN":
			return page(`{"token_id":"A","status":"OPEN"}`, ""), 200
		case "REDEEMABLE":
			return page(`{"token_id":"B","status":"REDEEMABLE"}`, ""), 200
		case "REDEEMABLE_LOST":
			// API status filters are not strictly exclusive: B repeats here.
			return page(`{"token_id":"B","status":"REDEEMABLE"},{"token_id":"C","status":"REDEEMABLE_LOST"}`, ""), 200
		case "CLOSED":
			if q["cursor"] == "" {
				return page(`{"token_id":"D","status":"CLOSED"}`, "p2"), 200
			}
			return page(`{"token_id":"E","status":"CLOSED"}`, ""), 200
		}
		return `{}`, 400
	})
	c := testClient(s.srv.URL)
	defer c.Close()

	got, trunc, err := c.FetchAllPositionsCapped(context.Background(), "0xW")
	if err != nil {
		t.Fatal(err)
	}
	if trunc {
		t.Error("unexpected truncation")
	}
	var ids []string
	for _, p := range got {
		ids = append(ids, p.TokenID)
	}
	if want := "A,B,C,D,E"; strings.Join(ids, ",") != want {
		t.Errorf("token ids = %v, want %s (deduped, all four statuses, cursor followed)", ids, want)
	}
	for _, q := range s.queries {
		if q["user"] != "0xW" {
			t.Errorf("query missing user: %v", q)
		}
	}
}

func TestFetchAllPositionsErrorPropagates(t *testing.T) {
	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		if q["status"] == "CLOSED" {
			return `{"error":"nope"}`, 400
		}
		return page("", ""), 200
	})
	c := testClient(s.srv.URL)
	defer c.Close()
	if _, _, err := c.FetchAllPositionsCapped(context.Background(), "0xW"); err == nil {
		t.Fatal("expected error when one status fetch fails (must not silently drop CLOSED)")
	}
}

func TestFetchPagedTruncatesAtCap(t *testing.T) {
	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		return page(`{"token_id":"X"},{"token_id":"Y"}`, "more"), 200
	})
	c := testClient(s.srv.URL)
	defer c.Close()
	rows, trunc, err := fetchPaged[Position](context.Background(), c, "/v2/positions", map[string][]string{"user": {"w"}}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || !trunc {
		t.Errorf("rows=%d truncated=%v, want 3 rows and truncated", len(rows), trunc)
	}
}

func TestFetchUserTradesSinceStopsAtBoundAndSendsTakerOnly(t *testing.T) {
	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		if q["cursor"] == "" {
			return page(`{"timestamp":300},{"timestamp":200}`, "c2"), 200
		}
		return page(`{"timestamp":100},{"timestamp":50}`, ""), 200
	})
	c := testClient(s.srv.URL)
	defer c.Close()
	trades, trunc, err := c.FetchUserTradesSince(context.Background(), "0xW", false, 150, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(trades) != 2 || trunc {
		t.Errorf("got %d trades truncated=%v, want 2 trades (300, 200)", len(trades), trunc)
	}
	if len(s.queries) != 2 || s.queries[0]["taker_only"] != "false" {
		t.Errorf("queries = %v, want taker_only=false", s.queries)
	}
}

func TestFetchUserTradesSinceRowCap(t *testing.T) {
	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		return page(`{"timestamp":300},{"timestamp":299}`, "more"), 200
	})
	c := testClient(s.srv.URL)
	defer c.Close()
	trades, trunc, err := c.FetchUserTradesSince(context.Background(), "0xW", true, 0, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(trades) != 3 || !trunc {
		t.Errorf("got %d trades truncated=%v, want 3 and truncated", len(trades), trunc)
	}
}

func TestV2ParamNamesMarketEndpoints(t *testing.T) {
	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		switch path {
		case "/v2/trades":
			return page(`{"proxy_wallet":"0xA","token_id":"T","condition_id":"0xC","size":10,"price":0.4,"timestamp":5,"side":"BUY"}`, ""), 200
		case "/v2/oi":
			return page(`{"condition_id":"0xC","value":1234.5}`, ""), 200
		case "/v2/holders":
			return page(`{"token_id":"T","holders":[{"proxy_wallet":"0xA","amount":9}]}`, ""), 200
		case "/v2/positions":
			return page(`{"token_id":"T","condition_id":"0xC","current_size":7,"avg_price":0.3}`, ""), 200
		}
		return `{}`, 404
	})
	c := testClient(s.srv.URL)
	defer c.Close()
	ctx := context.Background()

	trades, err := c.FetchTrades(ctx, "0xC", 50)
	if err != nil || len(trades) != 1 || trades[0].ProxyWallet != "0xA" || trades[0].TokenID != "T" {
		t.Fatalf("FetchTrades = %+v, %v", trades, err)
	}
	oi, err := c.FetchOpenInterest(ctx, "0xC")
	if err != nil || oi != 1234.5 {
		t.Fatalf("FetchOpenInterest = %v, %v", oi, err)
	}
	groups, err := c.FetchHolders(ctx, "0xC", 50)
	if err != nil || len(groups) != 1 || groups[0].Token != "T" || groups[0].Holders[0].ProxyWallet != "0xA" {
		t.Fatalf("FetchHolders = %+v, %v", groups, err)
	}
	pos, err := c.FetchPositions(ctx, "0xA", "0xC")
	if err != nil || len(pos) != 1 || pos[0].CurrentSize != 7 {
		t.Fatalf("FetchPositions = %+v, %v", pos, err)
	}
	if s.queries[0]["taker_only"] != "true" {
		t.Errorf("market-mode trades must be taker-only (maker legs would be flagged as whales): %v", s.queries[0])
	}
	for _, q := range s.queries {
		if q["condition"] != "0xC" && q["user"] == "" {
			t.Errorf("market endpoint did not send condition=: %v", q)
		}
	}
}

// The live API orders positions by realized P&L (best first) unless told
// otherwise, and its status filter is not exclusive: OPEN, REDEEMABLE and
// REDEEMABLE_LOST all return the same non-closed rows.
func TestFetchAllPositionsSendsNewestFirstSort(t *testing.T) {
	s := newV2Server(t, func(path string, q map[string]string) (string, int) { return page("", ""), 200 })
	c := testClient(s.srv.URL)
	defer c.Close()
	if _, _, err := c.FetchAllPositionsCapped(context.Background(), "0xW"); err != nil {
		t.Fatal(err)
	}
	if len(s.queries) != 4 {
		t.Fatalf("expected one request per status, got %d", len(s.queries))
	}
	for _, q := range s.queries {
		if q["sort_by"] != "TIMESTAMP" || q["sort_direction"] != "DESC" {
			t.Errorf("positions must be requested newest-first, got %v", q)
		}
	}
}

func TestFetchAllPositionsAliasedStatusesStopAfterFirstPage(t *testing.T) {
	nonClosed := page(`{"token_id":"A"},{"token_id":"B"}`, "next-page")
	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		if q["status"] == "CLOSED" {
			return page(`{"token_id":"C"}`, ""), 200
		}
		if q["cursor"] != "" { // second page of the non-closed set
			return page(`{"token_id":"D"}`, ""), 200
		}
		return nonClosed, 200 // live behaviour: every non-closed status returns the same rows
	})
	c := testClient(s.srv.URL)
	defer c.Close()
	got, _, err := c.FetchAllPositionsCapped(context.Background(), "0xW")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, p := range got {
		ids = append(ids, p.TokenID)
	}
	if strings.Join(ids, ",") != "A,B,D,C" {
		t.Errorf("ids = %v want A,B,D,C", ids)
	}
	// OPEN: 2 pages. REDEEMABLE / REDEEMABLE_LOST: 1 page each, abandoned as aliases. CLOSED: 1 page.
	if len(s.queries) != 5 {
		t.Errorf("requests = %d want 5 (aliased statuses must not be re-paged)", len(s.queries))
	}
}

func TestFetchAllPositionsPerStatusCapDoesNotStarveClosed(t *testing.T) {
	old := maxPositionsPerStatus
	maxPositionsPerStatus = 3
	defer func() { maxPositionsPerStatus = old }()

	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		if q["status"] == "CLOSED" {
			return page(`{"token_id":"closed-1","status":"CLOSED"}`, ""), 200
		}
		// An endless non-closed set: always a full page and always another cursor.
		n := len(q["cursor"])
		return page(fmt.Sprintf(`{"token_id":"o%d-a"},{"token_id":"o%d-b"}`, n, n), q["cursor"]+"x"), 200
	})
	c := testClient(s.srv.URL)
	defer c.Close()
	got, trunc, err := c.FetchAllPositionsCapped(context.Background(), "0xW")
	if err != nil {
		t.Fatal(err)
	}
	if !trunc {
		t.Error("the capped non-closed pass must report truncated")
	}
	hasClosed := false
	for _, p := range got {
		if p.TokenID == "closed-1" {
			hasClosed = true
		}
	}
	if !hasClosed {
		t.Error("CLOSED positions must still be fetched after a capped non-closed pass")
	}
}

// The first CheckMarket of a market only seeds its checkpoint: backlog trades
// (possibly hours old) must not alert. Trades after that do.
func TestCheckMarketSkipsBacklogOnFirstCheck(t *testing.T) {
	var mu sync.Mutex
	rows := `{"proxy_wallet":"0xold","token_id":"t1","condition_id":"c1","size":10000,"price":0.5,"timestamp":100,"side":"BUY"}`
	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		if path != "/v2/trades" {
			return `{}`, 404 // enrichment degrades gracefully
		}
		mu.Lock()
		defer mu.Unlock()
		return page(rows, ""), 200
	})
	cfg := defaults()
	cfg.DataBaseURL, cfg.GammaBaseURL, cfg.CLOBBaseURL = s.srv.URL, s.srv.URL, s.srv.URL
	cfg.RateLimitRPS = 0
	d := NewDetector(NewClient(cfg), cfg)
	tm := TrackedMarket{Market: Market{ConditionID: "c1"}, OI: 20000}

	alerts, err := d.CheckMarket(context.Background(), tm)
	if err != nil || len(alerts) != 0 {
		t.Fatalf("first check: got %d alerts, err %v; want 0 (backlog)", len(alerts), err)
	}

	mu.Lock()
	rows = `{"proxy_wallet":"0xnew","token_id":"t1","condition_id":"c1","size":10000,"price":0.5,"timestamp":200,"side":"BUY"},` + rows
	mu.Unlock()
	alerts, err = d.CheckMarket(context.Background(), tm)
	if err != nil || len(alerts) != 1 || alerts[0].Trade.Wallet != "0xnew" {
		t.Fatalf("second check: got %+v, err %v; want one alert for 0xnew", alerts, err)
	}
}

// A market with no trades at its first check is still seeded, so its first
// real trade alerts instead of being mistaken for backlog.
func TestCheckMarketSeedsEmptyMarket(t *testing.T) {
	var mu sync.Mutex
	rows := ""
	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		if path != "/v2/trades" {
			return `{}`, 404
		}
		mu.Lock()
		defer mu.Unlock()
		return page(rows, ""), 200
	})
	cfg := defaults()
	cfg.DataBaseURL, cfg.GammaBaseURL, cfg.CLOBBaseURL = s.srv.URL, s.srv.URL, s.srv.URL
	cfg.RateLimitRPS = 0
	d := NewDetector(NewClient(cfg), cfg)
	tm := TrackedMarket{Market: Market{ConditionID: "c1"}, OI: 20000}

	if alerts, _ := d.CheckMarket(context.Background(), tm); len(alerts) != 0 {
		t.Fatalf("empty first check alerted")
	}
	mu.Lock()
	rows = `{"proxy_wallet":"0xnew","token_id":"t1","condition_id":"c1","size":10000,"price":0.5,"timestamp":200,"side":"BUY"}`
	mu.Unlock()
	if alerts, _ := d.CheckMarket(context.Background(), tm); len(alerts) != 1 {
		t.Fatalf("got %d alerts after first real trade, want 1", len(alerts))
	}
}
