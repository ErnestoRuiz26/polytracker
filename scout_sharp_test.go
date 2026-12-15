package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --- watchlist file ---------------------------------------------------------

func TestWatchlistSharpsSectionRoundtrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "watchlist.json")
	wl, err := LoadWatchlist(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wl.Upsert(WatchlistEntry{Wallet: "0xWHALE", Verdict: verdictWatch}); err != nil {
		t.Fatal(err)
	}
	isNew, err := wl.UpsertSharp(SharpEntry{Wallet: "0xSHARP", Status: sharpStatusSharp, Score: 3, TriggeredBy: "Q1", Truncated: true})
	if err != nil || !isNew {
		t.Fatalf("UpsertSharp new=%v err=%v", isNew, err)
	}

	// The file has two separate sections.
	raw, _ := os.ReadFile(path)
	var f map[string]map[string]json.RawMessage
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if _, ok := f["whales"]["0xwhale"]; !ok {
		t.Errorf("whale missing from the whales section: %s", raw)
	}
	if _, ok := f["sharps"]["0xsharp"]; !ok {
		t.Errorf("sharp missing from the sharps section: %s", raw)
	}
	if _, ok := f["whales"]["0xsharp"]; ok {
		t.Error("a sharp must not appear in the whales section")
	}

	// Reload: both survive; sharp keeps its flags; AddedAt/TriggeredBy preserved on update.
	wl2, err := LoadWatchlist(path)
	if err != nil {
		t.Fatal(err)
	}
	if wl2.Len() != 1 || wl2.LenSharps() != 1 {
		t.Fatalf("Len=%d LenSharps=%d", wl2.Len(), wl2.LenSharps())
	}
	e, ok := wl2.GetSharp("0xSharp")
	if !ok || !e.Truncated || e.Score != 3 || e.AddedAt == "" || e.CheckedAt == "" {
		t.Fatalf("sharp entry = %+v", e)
	}
	isNew, _ = wl2.UpsertSharp(SharpEntry{Wallet: "0xsharp", Status: sharpStatusFailing, TriggeredBy: "other"})
	e2, _ := wl2.GetSharp("0xsharp")
	if isNew || e2.AddedAt != e.AddedAt || e2.TriggeredBy != "Q1" || e2.Status != sharpStatusFailing {
		t.Errorf("update must keep AddedAt/TriggeredBy and change status: %+v", e2)
	}
}

func TestWatchlistRefusesLegacyFormat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "watchlist.json")
	legacy := `{"wallets":{"0xold":{"wallet":"0xold","verdict":"WATCH"}}}`
	if err := os.WriteFile(path, []byte(legacy), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadWatchlist(path); err == nil {
		t.Fatal("old-format file must be refused, not silently overwritten")
	}
	if b, _ := os.ReadFile(path); string(b) != legacy {
		t.Error("the legacy file must be left untouched")
	}
}

func TestNewWatchlistFileHasBothSections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "watchlist.json")
	if _, err := LoadWatchlist(path); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), `"whales"`) || !strings.Contains(string(raw), `"sharps"`) {
		t.Errorf("fresh file: %s", raw)
	}
}

// --- decisions ----------------------------------------------------------------

func TestDecideSharp(t *testing.T) {
	for _, tt := range []struct {
		qualifies, onList bool
		want              sharpAction
	}{
		{true, false, sharpAdd},
		{true, true, sharpRefresh},
		{false, true, sharpFail}, // kept, flagged; never deleted
		{false, false, sharpSkip},
	} {
		if got := decideSharp(tt.qualifies, tt.onList); got != tt.want {
			t.Errorf("qualifies=%v onList=%v: %s want %s", tt.qualifies, tt.onList, got, tt.want)
		}
	}
}

func TestNewSharpEntryFailingKeepsReasons(t *testing.T) {
	in := goodSharpInputs()
	in.RebateUSD = 1e9
	res := EvaluateSharp(defaultSharpConfig(), in)
	e := newSharpEntry("0xw", "Q", res, sharpStatusFailing)
	if e.Status != sharpStatusFailing || len(e.FailedRules) == 0 || !strings.Contains(strings.Join(e.FailedRules, "|"), "rebate_farmer") {
		t.Errorf("failing entry must say why: %+v", e.FailedRules)
	}
	ok := newSharpEntry("0xw", "Q", EvaluateSharp(defaultSharpConfig(), goodSharpInputs()), sharpStatusSharp)
	if len(ok.FailedRules) != 0 || ok.Score != len(ok.Signals) {
		t.Errorf("sharp entry: %+v", ok)
	}
}

func TestConsiderQueuesSharpAndWhaleJobsIndependently(t *testing.T) {
	// Longshot buyer: profitable on a real sample but a low win rate. Not a
	// whale-WATCH candidate, yet worth the sharp evaluation.
	longshot := &WalletStatsInfo{TotalPnl: 900, WinRate: 0.20, Decided: 60, Positions: 60}
	s := scoutForTest(t)
	s.Consider([]WhaleTrade{alertWithStats("0xL", longshot)})
	if len(s.queue) != 1 || (<-s.queue).kind != jobSharp {
		t.Error("low-win-rate profitable wallet must be queued for sharp evaluation only")
	}

	both := &WalletStatsInfo{TotalPnl: 900, WinRate: 0.60, Decided: 60, Positions: 60}
	s = scoutForTest(t)
	s.Consider([]WhaleTrade{alertWithStats("0xB", both)})
	if len(s.queue) != 2 {
		t.Errorf("queued = %d want a whale job and a sharp job", len(s.queue))
	}

	for name, st := range map[string]*WalletStatsInfo{
		"too few positions": {TotalPnl: 900, WinRate: 0.20, Decided: 29, Positions: 29},
		"unprofitable":      {TotalPnl: 0, WinRate: 0.20, Decided: 60, Positions: 60},
	} {
		s = scoutForTest(t)
		s.Consider([]WhaleTrade{alertWithStats("0xN", st)})
		if len(s.queue) != 0 {
			t.Errorf("%s: should not be queued", name)
		}
	}

	s = scoutForTest(t)
	s.cfg.Sharp.Enabled = false
	s.Consider([]WhaleTrade{alertWithStats("0xD", longshot)})
	if len(s.queue) != 0 {
		t.Error("sharp.enabled=false must queue nothing")
	}
}

// --- end to end through the fake v2 API ---------------------------------------

// sharpFake serves one wallet's data over the Data API v2 + Gamma shapes. The
// fixture is generated from goodSharpInputs so it is known to qualify.
type sharpFake struct {
	in         SharpInputs
	wallet     string
	failPath   string // path that answers HTTP 400
	rebateRows []Activity
}

func (f *sharpFake) handler(t *testing.T) func(path string, q map[string]string) (string, int) {
	return func(path string, q map[string]string) (string, int) {
		if f.failPath != "" && path == f.failPath {
			return `{"error":"boom"}`, 400
		}
		switch path {
		case "/v2/positions":
			if q["status"] != "CLOSED" {
				return page("", ""), 200
			}
			var rows []string
			for _, p := range f.in.Positions {
				rows = append(rows, fmt.Sprintf(
					`{"token_id":%q,"condition_id":%q,"slug":%q,"avg_price":%v,"total_size":%v,"total_pnl":%v,"first_entry_at":%d,"last_event_at":%d,"status":"CLOSED"}`,
					p.TokenID, p.ConditionID, p.Slug, p.AvgPrice, p.Invested/p.AvgPrice, p.PnL, p.FirstEntryAt, p.LastEventAt))
			}
			return page(strings.Join(rows, ","), ""), 200
		case "/markets": // Gamma
			var rows []string
			for _, id := range strings.Split(q["condition_ids"], ",") {
				for _, p := range f.in.Positions {
					if p.ConditionID != id {
						continue
					}
					prices := `["0","1"]`
					if p.Outcome == 1 {
						prices = `["1","0"]`
					}
					rows = append(rows, fmt.Sprintf(
						`{"conditionId":%q,"closed":true,"closedTime":%q,"outcomePrices":%q,"clobTokenIds":%q,"tags":[{"label":"NBA"}]}`,
						id, p.CloseTime.UTC().Format("2006-01-02 15:04:05")+"+00", prices, fmt.Sprintf(`["%s","%s-opp"]`, p.TokenID, p.TokenID)))
				}
			}
			return "[" + strings.Join(rows, ",") + "]", 200
		case "/v2/trades":
			var rows []string
			n := 0
			for _, tr := range f.in.Fills {
				if q["taker_only"] == "true" && n >= f.in.TakerFills {
					break
				}
				n++
				rows = append(rows, fmt.Sprintf(`{"timestamp":%d,"condition_id":%q,"token_id":%q,"side":"BUY","slug":%q}`,
					tr.Timestamp, tr.ConditionID, tr.TokenID, tr.Slug))
			}
			return page(strings.Join(rows, ","), ""), 200
		case "/v2/activity":
			var rows []string
			for _, r := range f.rebateRows {
				rows = append(rows, fmt.Sprintf(`{"type":%q,"usdc_size":%v,"timestamp":%d}`, r.Type, r.USDCSize, r.Timestamp))
			}
			return page(strings.Join(rows, ","), ""), 200
		case "/v2/prices-history":
			return page(`{"timestamp":1,"price":0.9}`, ""), 200
		}
		t.Errorf("unexpected request path %s", path)
		return `{}`, 404
	}
}

// shiftToNow moves the fixture's clock so "now" in the test is the real now:
// the scout evaluates with time.Now().
func shiftToNow(in SharpInputs) SharpInputs {
	d := time.Since(testNow)
	out := in
	out.Positions = append([]SharpPosition(nil), in.Positions...)
	for i := range out.Positions {
		p := &out.Positions[i]
		p.CloseTime = p.CloseTime.Add(d)
		p.FirstEntryAt += int64(d.Seconds())
		p.LastEventAt += int64(d.Seconds())
	}
	out.Fills = append([]Trade(nil), in.Fills...)
	for i := range out.Fills {
		out.Fills[i].Timestamp += int64(d.Seconds())
	}
	return out
}

func e2eScout(t *testing.T, f *sharpFake) (*Scout, *Watchlist) {
	t.Helper()
	srv := newV2Server(t, f.handler(t))
	cfg := defaults()
	cfg.GammaBaseURL, cfg.DataBaseURL, cfg.CLOBBaseURL, cfg.RateLimitRPS = srv.srv.URL, srv.srv.URL, srv.srv.URL, 0
	wl, err := LoadWatchlist(filepath.Join(t.TempDir(), "watchlist.json"))
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(cfg)
	t.Cleanup(c.Close)
	return NewScout(c, cfg, wl, nil), wl
}

func TestEndToEndQualifyingWalletIsSavedAsSharp(t *testing.T) {
	f := &sharpFake{in: shiftToNow(goodSharpInputs()), wallet: "0xW"}
	s, wl := e2eScout(t, f)

	s.evaluateSharp(context.Background(), scoutJob{kind: jobSharp, wallet: "0xW", triggeredBy: "Q?"})

	e, ok := wl.GetSharp("0xw")
	if !ok {
		t.Fatal("qualifying wallet was not saved in the sharps section")
	}
	if e.Status != sharpStatusSharp || e.Metrics.Entries != 40 || e.TriggeredBy != "Q?" || e.Truncated {
		t.Errorf("entry = %+v", e)
	}
	if _, isWhale := wl.Get("0xw"); isWhale {
		t.Error("a sharp must not be written to the whales section")
	}
}

func TestEndToEndAPIErrorSavesNothing(t *testing.T) {
	for _, bad := range []string{"/v2/activity", "/v2/positions", "/markets", "/v2/trades"} {
		f := &sharpFake{in: shiftToNow(goodSharpInputs()), failPath: bad}
		s, wl := e2eScout(t, f)
		s.evaluateSharp(context.Background(), scoutJob{kind: jobSharp, wallet: "0xW"})
		if wl.LenSharps() != 0 {
			t.Errorf("%s failing: wallet must not be saved", bad)
		}
	}
}

func TestEndToEndAPIErrorDoesNotDowngradeSavedSharp(t *testing.T) {
	f := &sharpFake{in: shiftToNow(goodSharpInputs()), failPath: "/v2/activity"}
	s, wl := e2eScout(t, f)
	if _, err := wl.UpsertSharp(SharpEntry{Wallet: "0xw", Status: sharpStatusSharp}); err != nil {
		t.Fatal(err)
	}
	s.evaluateSharp(context.Background(), scoutJob{kind: jobSharp, wallet: "0xw"})
	if e, _ := wl.GetSharp("0xw"); e.Status != sharpStatusSharp {
		t.Errorf("an API error is not evidence the wallet failed; status = %s", e.Status)
	}
}

func TestEndToEndRecheckMarksFailingNeverDeletes(t *testing.T) {
	f := &sharpFake{in: shiftToNow(goodSharpInputs()), rebateRows: []Activity{{Type: "MAKER_REBATE", USDCSize: 1e9}}}
	s, wl := e2eScout(t, f)
	if _, err := wl.UpsertSharp(SharpEntry{Wallet: "0xw", Status: sharpStatusSharp, TriggeredBy: "Q"}); err != nil {
		t.Fatal(err)
	}
	s.evaluateSharp(context.Background(), scoutJob{kind: jobSharp, wallet: "0xw"})
	e, ok := wl.GetSharp("0xw")
	if !ok {
		t.Fatal("a wallet that stopped qualifying must be kept, not deleted")
	}
	if e.Status != sharpStatusFailing || !strings.Contains(strings.Join(e.FailedRules, " "), "rebate_farmer") {
		t.Errorf("entry should be failing with the reason: %+v", e)
	}
	if e.TriggeredBy != "Q" {
		t.Errorf("TriggeredBy lost: %q", e.TriggeredBy)
	}
}

func TestEndToEndNonQualifyingUnsavedWalletIsNotSaved(t *testing.T) {
	f := &sharpFake{in: shiftToNow(goodSharpInputs()), rebateRows: []Activity{{Type: "REWARD", USDCSize: 1e9}}}
	s, wl := e2eScout(t, f)
	s.evaluateSharp(context.Background(), scoutJob{kind: jobSharp, wallet: "0xw"})
	if wl.LenSharps() != 0 {
		t.Error("rebate farmer must not be saved")
	}
}

func TestEndToEndTruncatedHistoryIsStillJudgedAndFlagged(t *testing.T) {
	f := &sharpFake{in: shiftToNow(goodSharpInputs())}
	s, wl := e2eScout(t, f)
	// The fake returns every fill on one page; cap rows below that so the
	// fetch reports truncation (while the wallet still qualifies on what came back).
	s.cfg.Sharp.MaxTradeRows = 20
	// A page that is full and has a next cursor is what signals truncation:
	f2 := f.handler(t)
	srv := newV2Server(t, func(path string, q map[string]string) (string, int) {
		body, code := f2(path, q)
		if path == "/v2/trades" && q["cursor"] == "" {
			body = strings.Replace(body, `"next_cursor":null`, `"next_cursor":"more"`, 1)
			body = strings.Replace(body, `"has_more":false`, `"has_more":true`, 1)
		}
		if path == "/v2/trades" && q["cursor"] != "" {
			return page("", ""), 200
		}
		return body, code
	})
	s.cfg.GammaBaseURL, s.cfg.DataBaseURL = srv.srv.URL, srv.srv.URL
	c := NewClient(s.cfg)
	defer c.Close()
	s.client = c

	s.evaluateSharp(context.Background(), scoutJob{kind: jobSharp, wallet: "0xW"})
	e, ok := wl.GetSharp("0xw")
	if !ok {
		t.Fatal("truncated history must still be judged on what was fetched")
	}
	if !e.Truncated {
		t.Error("entry must record truncated=true")
	}
}

func TestSharpsEvaluatedSeriallyThroughQueue(t *testing.T) {
	f := &sharpFake{in: shiftToNow(goodSharpInputs())}
	s, wl := e2eScout(t, f)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()

	s.enqueue(scoutJob{kind: jobSharp, wallet: "0xQ", triggeredBy: "Q"})
	deadline := time.Now().Add(10 * time.Second)
	for wl.LenSharps() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if wl.LenSharps() != 1 {
		t.Error("queued sharp job was never processed")
	}
}
