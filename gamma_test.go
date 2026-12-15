package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

func gm(closed bool, prices string) GammaMarket {
	return GammaMarket{Closed: closed, OutcomePricesRaw: prices, ClobTokenIDsRaw: `["A","B"]`}
}

func TestGammaResolved(t *testing.T) {
	for _, tt := range []struct {
		name string
		m    GammaMarket
		want bool
	}{
		{"settled yes", gm(true, `["1","0"]`), true},
		{"settled no", gm(true, `["0","1"]`), true},
		{"void 50/50", gm(true, `["0.5","0.5"]`), true},
		{"closed but live prices", gm(true, `["0.97","0.03"]`), false},
		{"open market", gm(false, `["1","0"]`), false},
		{"missing prices", gm(true, ``), false},
		{"price/token count mismatch", gm(true, `["1"]`), false},
	} {
		if got := tt.m.Resolved(); got != tt.want {
			t.Errorf("%s: %v want %v", tt.name, got, tt.want)
		}
	}
}

func TestGammaTokenOutcomesAndTimes(t *testing.T) {
	m := gm(true, `["1", "0"]`)
	m.ClosedTimeRaw = "2025-02-25 01:04:18+00"
	m.EndDateRaw = "2025-02-28T12:00:00Z"
	out, ok := m.TokenOutcomes()
	if !ok || out["A"] != 1 || out["B"] != 0 {
		t.Fatalf("outcomes = %v ok=%v", out, ok)
	}
	if got := m.CloseTime(); !got.Equal(time.Date(2025, 2, 25, 1, 4, 18, 0, time.UTC)) {
		t.Errorf("CloseTime = %v", got)
	}
	m.ClosedTimeRaw = "2026-12-15 07:20:25.507984+00" // fractional seconds
	if m.CloseTime().IsZero() {
		t.Error("fractional-second closedTime must parse")
	}
	m.ClosedTimeRaw = ""
	if got := m.CloseTime(); !got.Equal(time.Date(2025, 2, 28, 12, 0, 0, 0, time.UTC)) {
		t.Errorf("fallback to endDate failed: %v", got)
	}
}

func TestFetchGammaMarketsBatchesOf100WithClosedAny(t *testing.T) {
	var batches []int
	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		batches = append(batches, len(strings.Split(q["condition_ids"], ",")))
		if q["closed"] != "any" || q["include_tag"] != "true" {
			t.Errorf("gamma query must send closed=any and include_tag=true: %v", q)
		}
		var rows []string
		for _, id := range strings.Split(q["condition_ids"], ",") {
			rows = append(rows, `{"conditionId":"`+id+`","closed":true}`)
		}
		return "[" + strings.Join(rows, ",") + "]", 200
	})
	c := testClient(s.srv.URL)
	defer c.Close()
	var ids []string
	for i := 0; i < 250; i++ {
		ids = append(ids, "0x"+strings.Repeat("a", 3)+string(rune('a'+i/26))+string(rune('a'+i%26)))
	}
	got, err := c.FetchGammaMarkets(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 250 {
		t.Errorf("got %d markets want 250", len(got))
	}
	if len(batches) != 3 || batches[0] != 100 || batches[1] != 100 || batches[2] != 50 {
		t.Errorf("batches = %v want [100 100 50]", batches)
	}
}

func TestFetchGammaMarketsBatchErrorFails(t *testing.T) {
	s := newV2Server(t, func(path string, q map[string]string) (string, int) { return `{"error":"x"}`, 400 })
	c := testClient(s.srv.URL)
	defer c.Close()
	if _, err := c.FetchGammaMarkets(context.Background(), []string{"0xa"}); err == nil {
		t.Error("a failed batch must surface as an error")
	}
}

func TestResolveClosedMarkets(t *testing.T) {
	s := newV2Server(t, func(path string, q map[string]string) (string, int) {
		return `[{"conditionId":"0xdone","closed":true,"outcomePrices":"[\"1\",\"0\"]","clobTokenIds":"[\"A\",\"B\"]"},
		         {"conditionId":"0xlive","closed":false,"outcomePrices":"[\"0.4\",\"0.6\"]","clobTokenIds":"[\"C\",\"D\"]"}]`, 200
	})
	c := testClient(s.srv.URL)
	defer c.Close()
	got := resolveClosedMarkets(context.Background(), c, []string{"0xdone", "0xlive"})
	if !got["0xdone"] || got["0xlive"] {
		t.Errorf("closed set = %v", got)
	}
}

func TestBuildSharpPositionsJoin(t *testing.T) {
	markets := map[string]GammaMarket{
		"0xc": {
			ConditionID: "0xc", Closed: true,
			OutcomePricesRaw: `["1","0"]`, ClobTokenIDsRaw: `["W","L"]`,
			ClosedTimeRaw: "2026-01-02 03:04:05+00",
			Tags:          []GammaTag{{Label: "NBA"}, {Label: " "}},
		},
	}
	ps := buildSharpPositions([]Position{
		{TokenID: "W", ConditionID: "0xc", AvgPrice: 0.4, TotalSize: 10, TotalPnL: 6, FirstEntryAt: 5},
		{TokenID: "L", ConditionID: "0xc", AvgPrice: 0.6, TotalSize: 10, TotalPnL: -6},
		{TokenID: "X", ConditionID: "0xc"},       // token not in the market's list: unresolved
		{TokenID: "Z", ConditionID: "0xunknown"}, // Gamma doesn't know the market
	}, markets)
	if !ps[0].Resolved || ps[0].Outcome != 1 || ps[0].Invested != 4 || ps[0].Tags[0] != "nba" || len(ps[0].Tags) != 1 {
		t.Errorf("winner mis-joined: %+v", ps[0])
	}
	if !ps[1].Resolved || ps[1].Outcome != 0 {
		t.Errorf("loser mis-joined: %+v", ps[1])
	}
	if ps[2].Resolved || ps[3].Resolved {
		t.Error("tokens/markets missing from Gamma must stay unresolved")
	}
	if len(ps) != 4 {
		t.Error("unresolved positions must be kept so open losers count toward profit")
	}
}

func TestAlignTakerCount(t *testing.T) {
	all := []Trade{{Timestamp: 300}, {Timestamp: 200}, {Timestamp: 100}} // newest first, capped
	taker := []Trade{{Timestamp: 300}, {Timestamp: 150}, {Timestamp: 100}, {Timestamp: 50}}
	if got := alignTakerCount(all, taker, true); got != 3 {
		t.Errorf("capped window: %d want 3 (rows older than the all-fills window dropped)", got)
	}
	if got := alignTakerCount(all, taker, false); got != 4 {
		t.Errorf("uncapped window: %d want 4", got)
	}
}

func TestClosingLinePrice(t *testing.T) {
	pts := []PricePoint{{100, 0.30}, {200, 0.45}, {300, 0.90}}
	if p, ok := closingLinePrice(pts, 250); !ok || p != 0.45 {
		t.Errorf("got %v %v want 0.45", p, ok)
	}
	if _, ok := closingLinePrice(pts, 50); ok {
		t.Error("no sample before the cutoff must report not found")
	}
}
