package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testAlert(ts int64, side, outcome string, price float64) WhaleTrade {
	return WhaleTrade{
		Alert:  "WHALE_TRADE",
		Market: WhaleMarket{Question: "Will X happen?", ConditionID: "0xcond", MarketURL: "https://polymarket.com/event/x"},
		Trade: WhaleTradeLeg{Size: 1000, Price: price, USDValue: 1000 * price, Side: side, Outcome: outcome,
			Wallet: "0xABC", TxHash: "0xtx", Timestamp: ts},
		Context: WhaleContext{TradeToOIRatio: 0.1, SignalScore: 72, PositionAction: actionOpen,
			WalletStats: &WalletStatsInfo{TotalPnl: 5000, WinRate: 0.6, Decided: 40}},
	}
}

func approx(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestPrimaryCategoryPrefersBroadTag(t *testing.T) {
	tags := []GammaTag{{Label: "veto", Slug: "veto"}, {Label: "Trump", Slug: "trump"}, {Label: "Politics", Slug: "politics"}}
	if got := primaryCategory(tags); got != "Politics" {
		t.Fatalf("got %q", got)
	}
	if got := primaryCategory([]GammaTag{{Label: "Odd"}}); got != "Odd" {
		t.Fatalf("fallback got %q", got)
	}
}

func TestPriceAfterTakesLatestInRange(t *testing.T) {
	pts := []PricePoint{{100, 0.1}, {160, 0.2}, {170, 0.25}, {200, 0.3}}
	p, ok := priceAfter(pts, 100, 180)
	if !ok || p != 0.25 {
		t.Fatalf("got %v %v, want 0.25", p, ok)
	}
	if _, ok := priceAfter(pts, 201, 300); ok {
		t.Fatal("expected no sample after floor")
	}
}

func TestApplySettlementBuyAndSell(t *testing.T) {
	m := GammaMarket{
		Closed: true, OutcomesRaw: `["Yes","No"]`, ClobTokenIDsRaw: `["tY","tN"]`,
		OutcomePricesRaw: `["1","0"]`, Tags: []GammaTag{{Label: "Politics"}},
	}

	buy := newBackfillRow(testAlert(1000, "BUY", "Yes", 0.30))
	buy.Prices["1m"] = ptr(0.35)
	buy.applySettlement(m)
	if buy.Status != bfStatusWon || buy.WhaleCorrect == nil || !*buy.WhaleCorrect {
		t.Fatalf("buy: status %s correct %v", buy.Status, buy.WhaleCorrect)
	}
	if !approx(*buy.ExcessReturn, 0.70) || !approx(*buy.CopyReturn1m, 0.65) {
		t.Fatalf("buy returns: %v %v", *buy.ExcessReturn, *buy.CopyReturn1m)
	}
	if buy.TokenID != "tY" || buy.Category != "Politics" {
		t.Fatalf("token/category: %s %s", buy.TokenID, buy.Category)
	}

	// Selling YES is a bet against it: wrong when YES wins.
	sell := newBackfillRow(testAlert(1000, "SELL", "yes", 0.30))
	sell.applySettlement(m)
	if *sell.WhaleCorrect || !approx(*sell.ExcessReturn, -0.70) {
		t.Fatalf("sell: correct %v excess %v", *sell.WhaleCorrect, *sell.ExcessReturn)
	}
}

func TestApplySettlementOpenVoidUnknown(t *testing.T) {
	base := GammaMarket{OutcomesRaw: `["Yes","No"]`, ClobTokenIDsRaw: `["tY","tN"]`}

	open := base
	open.Closed, open.OutcomePricesRaw = true, `["0.97","0.03"]`
	r := newBackfillRow(testAlert(1, "BUY", "Yes", 0.3))
	r.applySettlement(open)
	if r.Status != bfStatusOpen || r.Settlement != nil {
		t.Fatalf("closed-but-unsettled should stay open, got %s", r.Status)
	}

	void := base
	void.Closed, void.OutcomePricesRaw = true, `["0.5","0.5"]`
	r = newBackfillRow(testAlert(1, "BUY", "Yes", 0.3))
	r.applySettlement(void)
	if r.Status != bfStatusVoid || r.WhaleCorrect != nil || !approx(*r.ExcessReturn, 0.2) {
		t.Fatalf("void: %s %v", r.Status, r.WhaleCorrect)
	}

	r = newBackfillRow(testAlert(1, "BUY", "Maybe", 0.3))
	r.applySettlement(base)
	if r.Status != bfStatusUnknown {
		t.Fatalf("unmatched outcome should be unknown, got %s", r.Status)
	}
}

func TestLoadAlertsMergesArchiveAndLogsDedup(t *testing.T) {
	dir := t.TempDir()
	a1 := testAlert(100, "BUY", "Yes", 0.2)
	a2 := testAlert(200, "BUY", "No", 0.4)

	raw1, _ := json.Marshal(a1)
	archive := filepath.Join(dir, "alerts.jsonl")
	if err := os.WriteFile(archive, append(append(raw1, '\n'), []byte("not json\n")...), 0644); err != nil {
		t.Fatal(err)
	}

	logDir := filepath.Join(dir, "logs")
	_ = os.MkdirAll(logDir, 0755)
	logLine := func(a WhaleTrade) string {
		b, _ := json.Marshal(map[string]any{"msg": "WHALE_TRADE_DETECTED", "full_alert": a})
		return string(b)
	}
	content := logLine(a1) + "\n" + logLine(a2) + "\n" + `{"msg":"poll_cycle_complete"}` + "\n"
	if err := os.WriteFile(filepath.Join(logDir, "session_track_x.log"), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}

	got, err := loadAlerts(archive, logDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Trade.Timestamp != 100 || got[1].Trade.Timestamp != 200 {
		t.Fatalf("got %d alerts: %+v", len(got), got)
	}
}

func TestSummarizeBackfill(t *testing.T) {
	mk := func(score float64, correct bool, excess float64, drift1m float64) BackfillRow {
		r := newBackfillRow(testAlert(1, "BUY", "Yes", 0.3))
		r.SignalScore = score
		r.Status = bfStatusWon
		r.WhaleCorrect = ptr(correct)
		r.ExcessReturn = ptr(excess)
		r.Drift["1m"] = ptr(drift1m)
		return r
	}
	rows := []BackfillRow{mk(85, true, 0.7, 0.02), mk(90, false, -0.3, -0.01), mk(30, true, 0.5, 0.03)}
	open := newBackfillRow(testAlert(2, "BUY", "Yes", 0.3))
	rows = append(rows, open)

	s := summarizeBackfill(rows)
	if s.Total != 4 || s.Resolved != 3 || s.Open != 1 {
		t.Fatalf("counts: %+v", s)
	}
	if h := s.Horizons[0]; h.N != 3 || !approx(h.MeanDrift, 0.04/3) {
		t.Fatalf("1m horizon: %+v", h)
	}
	var top ScoreBucketStat
	for _, b := range s.ByScore {
		if b.Label == "80-100" {
			top = b
		}
	}
	if top.N != 2 || !approx(top.Accuracy, 0.5) || !approx(top.MeanExcess, 0.2) {
		t.Fatalf("80-100 bucket: %+v", top)
	}
	if !approx(s.Overall.Accuracy, 2.0/3) {
		t.Fatalf("overall: %+v", s.Overall)
	}
}

// TestUpdateBackfillEndToEnd runs the whole pipeline against a fake API:
// alert 3h old on a resolved market gets short horizons and settlement; a
// second run with 25h+ elapsed fills 24h and marks the row complete.
func TestUpdateBackfillEndToEnd(t *testing.T) {
	alertTs := int64(1_700_000_000)
	var historyCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/markets":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"conditionId": "0xcond", "closed": true, "outcomes": `["Yes","No"]`,
				"clobTokenIds": `["tY","tN"]`, "outcomePrices": `["1","0"]`,
				"tags": []map[string]string{{"label": "Politics"}},
			}})
		case "/v2/prices-history":
			historyCalls++
			if r.URL.Query().Get("token_id") != "tY" {
				t.Errorf("wrong token %s", r.URL.Query().Get("token_id"))
			}
			pts := []map[string]any{
				{"timestamp": alertTs - 30, "price": 0.29}, // before trade: must be ignored
				{"timestamp": alertTs + 60, "price": 0.33},
				{"timestamp": alertTs + 300, "price": 0.36},
				{"timestamp": alertTs + 3600, "price": 0.40},
				{"timestamp": alertTs + 86400, "price": 0.55},
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": pts, "pagination": map[string]any{"next_cursor": nil}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	archive := filepath.Join(dir, "alerts.jsonl")
	raw, _ := json.Marshal(testAlert(alertTs, "BUY", "Yes", 0.30))
	_ = os.WriteFile(archive, append(raw, '\n'), 0644)
	out := filepath.Join(dir, "data", "backfill.json")

	client := testClient(srv.URL)
	opt := BackfillOptions{ArchivePath: archive, OutPath: out,
		Now: func() time.Time { return time.Unix(alertTs+3*3600, 0) }}

	tbl, err := updateBackfill(context.Background(), client, opt)
	if err != nil {
		t.Fatal(err)
	}
	if len(tbl.Rows) != 1 {
		t.Fatalf("rows: %d", len(tbl.Rows))
	}
	r := tbl.Rows[0]
	if *r.Prices["1m"] != 0.33 || !approx(*r.Drift["1h"], 0.10) || r.Prices["24h"] != nil {
		t.Fatalf("horizons after run 1: prices %v", r.Prices)
	}
	if r.Status != bfStatusWon || !*r.WhaleCorrect || !approx(*r.CopyReturn1m, 0.67) {
		t.Fatalf("settlement after run 1: %+v", r)
	}
	if !r.ShortDone || r.DayDone {
		t.Fatalf("done flags: short %v day %v", r.ShortDone, r.DayDone)
	}
	csv, err := os.ReadFile(filepath.Join(dir, "data", "backfill.csv"))
	if err != nil || !strings.Contains(string(csv), "drift_24h") || strings.Count(string(csv), "\n") != 2 {
		t.Fatalf("csv: %v %q", err, csv)
	}

	opt.Now = func() time.Time { return time.Unix(alertTs+26*3600, 0) }
	tbl, err = updateBackfill(context.Background(), client, opt)
	if err != nil {
		t.Fatal(err)
	}
	r = tbl.Rows[0]
	if r.Prices["24h"] == nil || *r.Prices["24h"] != 0.55 || !r.complete() {
		t.Fatalf("after run 2: %+v", r)
	}

	// Third run: row is complete, so no more history requests.
	before := historyCalls
	if _, err := updateBackfill(context.Background(), client, opt); err != nil {
		t.Fatal(err)
	}
	if historyCalls != before {
		t.Fatalf("complete row was refetched (%d → %d calls)", before, historyCalls)
	}
}

func TestAlerterArchivesAlerts(t *testing.T) {
	var log, arch strings.Builder
	a := NewAlerter(&log, nil)
	a.SetArchive(&arch)
	a.archiveAlert(testAlert(5, "BUY", "Yes", 0.2))
	var got WhaleTrade
	if err := json.Unmarshal([]byte(strings.TrimSpace(arch.String())), &got); err != nil || got.Trade.Timestamp != 5 {
		t.Fatalf("archive line: %v %q", err, arch.String())
	}
}
