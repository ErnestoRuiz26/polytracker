package main

import (
	"math"
	"strings"
	"testing"
	"time"
)

// --- helpers ---------------------------------------------------------------

var testNow = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

// entry builds a counted-eligible resolved position: one market, one token.
func entry(id string, price, outcome, invested, pnl float64) SharpPosition {
	return SharpPosition{
		TokenID: "tok-" + id, ConditionID: "cond-" + id,
		AvgPrice: price, Outcome: outcome, Invested: invested, PnL: pnl,
		Resolved: true, Tags: []string{"politics-x"},
		CloseTime: testNow.Add(-24 * time.Hour), LastEventAt: testNow.Add(-24 * time.Hour).Unix(),
	}
}

func repeatEntries(n int, price, outcome float64) []SharpPosition {
	var out []SharpPosition
	for i := 0; i < n; i++ {
		out = append(out, entry(string(rune('a'+i%26))+string(rune('a'+i/26)), price, outcome, 100, 0))
	}
	return out
}

func find(rs []RuleResult, name string) RuleResult {
	for _, r := range rs {
		if r.Name == name {
			return r
		}
	}
	panic("rule not found: " + name)
}

func below(x float64) float64 { return math.Nextafter(x, math.Inf(-1)) }
func above(x float64) float64 { return math.Nextafter(x, math.Inf(1)) }

// --- A. Required -----------------------------------------------------------

func TestRuleResolvedEntriesBoundary(t *testing.T) {
	cfg := defaultSharpConfig()
	for _, tt := range []struct {
		n    int
		want bool
	}{{29, false}, {30, true}, {31, true}} {
		if got := ruleResolvedEntries(cfg, tt.n).Pass; got != tt.want {
			t.Errorf("n=%d pass=%v want %v", tt.n, got, tt.want)
		}
	}
}

func TestRuleEdgeBoundary(t *testing.T) {
	cfg := defaultSharpConfig() // edge must be > 0
	tests := []struct {
		name string
		es   []SharpPosition
		want bool
	}{
		{"edge exactly 0 fails", []SharpPosition{entry("a", 0.5, 1, 100, 0), entry("b", 0.5, 0, 100, 0)}, false},
		{"edge just above 0 passes", []SharpPosition{entry("a", 0.5, 1, 100, 0), entry("b", 0.4, 0, 100, 0)}, true},
		{"negative edge fails", []SharpPosition{entry("a", 0.5, 0, 100, 0)}, false},
	}
	for _, tt := range tests {
		if got := ruleEdge(cfg, tt.es).Pass; got != tt.want {
			t.Errorf("%s: pass=%v want %v", tt.name, got, tt.want)
		}
	}
	if r := ruleEdge(cfg, nil); !r.Missing || r.Pass {
		t.Errorf("no entries must be Missing and failing, got %+v", r)
	}
}

func TestMeanEdgeIgnoresNothingButUsesOutcomeMinusPrice(t *testing.T) {
	es := []SharpPosition{entry("a", 0.3, 1, 1, 0), entry("b", 0.6, 0, 1, 0)} // +0.7, -0.6
	got, _ := meanEdge(es)
	if math.Abs(got-0.05) > 1e-12 {
		t.Errorf("edge = %v want 0.05", got)
	}
}

func TestZTestPValueBoundary(t *testing.T) {
	cfg := defaultSharpConfig() // p < 0.01
	// n wins at 0.5 each: z = sqrt(n). n=5 -> p~0.0127 (fail), n=6 -> p~0.0071 (pass).
	for _, tt := range []struct {
		n    int
		want bool
	}{{5, false}, {6, true}} {
		es := repeatEntries(tt.n, 0.5, 1)
		z, p, ok := zTest(es)
		if !ok || math.Abs(z-math.Sqrt(float64(tt.n))) > 1e-9 {
			t.Fatalf("n=%d z=%v ok=%v", tt.n, z, ok)
		}
		if got := ruleZTest(cfg, es).Pass; got != tt.want {
			t.Errorf("n=%d p=%.4f pass=%v want %v", tt.n, p, got, tt.want)
		}
	}
}

func TestZTestThresholdIsStrict(t *testing.T) {
	es := repeatEntries(6, 0.5, 1)
	_, p, _ := zTest(es)
	cfg := defaultSharpConfig()
	cfg.MaxPValue = p // p == threshold must fail (rule is p < threshold)
	if ruleZTest(cfg, es).Pass {
		t.Error("p == max_p_value must fail")
	}
	cfg.MaxPValue = above(p)
	if !ruleZTest(cfg, es).Pass {
		t.Error("p just under max_p_value must pass")
	}
}

func TestZTestNoVarianceIsMissing(t *testing.T) {
	// price 1.0 would be excluded upstream, but zTest itself must not divide by zero.
	if r := ruleZTest(defaultSharpConfig(), []SharpPosition{entry("a", 1, 1, 1, 0)}); !r.Missing {
		t.Errorf("zero variance must be Missing: %+v", r)
	}
}

func TestRuleROIBoundary(t *testing.T) {
	cfg := defaultSharpConfig() // ROI > 5%
	mk := func(pnl float64) []SharpPosition { return []SharpPosition{entry("a", 0.5, 1, 100, pnl)} }
	for _, tt := range []struct {
		pnl  float64
		want bool
	}{{4.99, false}, {5.0, false}, {5.01, true}} {
		if got := ruleROI(cfg, mk(tt.pnl)).Pass; got != tt.want {
			t.Errorf("pnl=%v pass=%v want %v", tt.pnl, got, tt.want)
		}
	}
	if r := ruleROI(cfg, []SharpPosition{entry("a", 0.5, 1, 0, 5)}); !r.Missing {
		t.Error("zero capital must be Missing")
	}
}

// drawdownEntries: +100 on a $100 entry, then a loss of `loss` on a $100 entry
// that starts after the first closes, so peak capital is $100 and the peak P&L
// is $100: drawdown = loss / 200.
func drawdownEntries(loss float64) []SharpPosition {
	a := entry("a", 0.5, 1, 100, 100)
	a.FirstEntryAt = testNow.Add(-10 * 24 * time.Hour).Unix()
	a.CloseTime = testNow.Add(-9 * 24 * time.Hour)
	b := entry("b", 0.5, 0, 100, -loss)
	b.FirstEntryAt = testNow.Add(-8 * 24 * time.Hour).Unix()
	b.CloseTime = testNow.Add(-7 * 24 * time.Hour)
	return []SharpPosition{a, b}
}

func TestMaxDrawdownBoundary(t *testing.T) {
	cfg := defaultSharpConfig() // drawdown <= 25%
	for _, tt := range []struct {
		loss float64
		want bool
	}{{49.99, true}, {50, true}, {50.01, false}} {
		r := ruleDrawdown(cfg, drawdownEntries(tt.loss))
		if r.Pass != tt.want {
			t.Errorf("loss=%v dd=%.4f pass=%v want %v", tt.loss, r.Value, r.Pass, tt.want)
		}
	}
	if dd, _ := maxDrawdown(drawdownEntries(50)); math.Abs(dd-0.25) > 1e-12 {
		t.Errorf("dd = %v want 0.25", dd)
	}
}

func TestMaxDrawdownThresholdInclusive(t *testing.T) {
	es := drawdownEntries(50)
	dd, _ := maxDrawdown(es)
	cfg := defaultSharpConfig()
	cfg.MaxDrawdown = dd
	if !ruleDrawdown(cfg, es).Pass {
		t.Error("drawdown == max must pass (rule is <=)")
	}
	cfg.MaxDrawdown = below(dd)
	if ruleDrawdown(cfg, es).Pass {
		t.Error("drawdown above max must fail")
	}
}

func TestMaxDrawdownPeakCapitalCountsOverlap(t *testing.T) {
	// Same P&L path, but the two entries overlap in time -> peak capital $200,
	// so the same $50 loss is a smaller drawdown (50 / (100+200)).
	es := drawdownEntries(50)
	es[1].FirstEntryAt = es[0].FirstEntryAt
	dd, ok := maxDrawdown(es)
	if !ok || math.Abs(dd-50.0/300.0) > 1e-12 {
		t.Errorf("dd = %v ok=%v want %v", dd, ok, 50.0/300.0)
	}
}

func TestProfitRulesBoundary(t *testing.T) {
	for _, tt := range []struct {
		v    float64
		want bool
	}{{-0.01, false}, {0, false}, {0.01, true}} {
		if got := ruleProfit("profit_all_time", tt.v).Pass; got != tt.want {
			t.Errorf("profit=%v pass=%v want %v", tt.v, got, tt.want)
		}
	}
}

func TestProfitWindowBoundaryAndOpenLosers(t *testing.T) {
	since := testNow.Add(-90 * 24 * time.Hour)
	ps := []SharpPosition{
		{PnL: 100, LastEventAt: since.Unix()},      // exactly at the edge: included
		{PnL: -30, LastEventAt: since.Unix() + 5},  // open loser inside window: counts
		{PnL: 9999, LastEventAt: since.Unix() - 1}, // outside window
	}
	if got := profitSince(ps, since); got != 70 {
		t.Errorf("profitSince = %v want 70", got)
	}
	if got := profitAll(ps); got != 100+(-30)+9999 {
		t.Errorf("profitAll = %v", got)
	}
}

func TestCategoryRuleBoundary(t *testing.T) {
	cfg := defaultSharpConfig() // >= 20 markets AND >= $500 at risk in one category
	mk := func(markets int, each float64) []SharpPosition {
		var es []SharpPosition
		for i := 0; i < markets; i++ {
			es = append(es, entry(string(rune('a'+i%26))+string(rune('a'+i/26)), 0.5, 1, each, 0))
		}
		return es
	}
	tests := []struct {
		name    string
		markets int
		each    float64
		want    bool
	}{
		{"19 markets, plenty at risk", 19, 1000, false},
		{"20 markets, exactly $500", 20, 25, true},
		{"20 markets, $499.80", 20, 24.99, false},
		{"21 markets, $525", 21, 25, true},
	}
	for _, tt := range tests {
		r := ruleCategory(cfg, categoryStats(cfg, mk(tt.markets, tt.each)))
		if r.Pass != tt.want {
			t.Errorf("%s: pass=%v want %v (%s)", tt.name, r.Pass, tt.want, r.Detail)
		}
	}
}

func TestCategoryMustBeOneCategory(t *testing.T) {
	cfg := defaultSharpConfig()
	var es []SharpPosition
	for i := 0; i < 40; i++ { // 40 markets split 20/20 over two tags, but each tag only $250 at risk
		e := entry(string(rune('a'+i%26))+string(rune('a'+i/26)), 0.5, 1, 12.5, 0)
		e.Tags = []string{"tag-" + string(rune('a'+i%2))}
		es = append(es, e)
	}
	if ruleCategory(cfg, categoryStats(cfg, es)).Pass {
		t.Error("dollars split across categories must not satisfy the single-category rule")
	}
}

func TestCategoryIgnoresGenericTags(t *testing.T) {
	cfg := defaultSharpConfig()
	e := entry("a", 0.5, 1, 1000, 0)
	e.Tags = []string{"recurring", "hide from new"}
	if cats := categoryStats(cfg, []SharpPosition{e}); len(cats) != 0 {
		t.Errorf("ignored tags must not form categories: %+v", cats)
	}
}

func TestEntriesAtOrAbove90cDoNotCount(t *testing.T) {
	cfg := defaultSharpConfig()
	ps := []SharpPosition{
		entry("a", 0.8999, 1, 10, 1), // counts
		entry("b", 0.90, 1, 10, 1),   // excluded (>= 0.90)
		entry("c", 0.95, 1, 10, 1),   // excluded
	}
	if got := len(countedEntries(cfg, ps)); got != 1 {
		t.Errorf("counted = %d want 1", got)
	}
	// Excluding is not rejecting: unresolved positions and zero-cost rows are
	// skipped too, and none of it trips a disqualifier.
	unresolved := entry("d", 0.5, 1, 10, 1)
	unresolved.Resolved = false
	free := entry("e", 0.5, 1, 0, 0)
	if got := len(countedEntries(cfg, []SharpPosition{unresolved, free})); got != 0 {
		t.Errorf("unresolved/no-cost rows counted: %d", got)
	}
}

func TestHighPriceEntriesStillCountTowardProfitAndNotRejectWallet(t *testing.T) {
	cfg := defaultSharpConfig()
	in := goodSharpInputs()
	extra := entry("hi", 0.97, 1, 100, 3) // excluded from the record, included in profit
	in.Positions = append(in.Positions, extra)
	res := EvaluateSharp(cfg, in)
	if !res.Qualifies {
		t.Fatalf("a >= $0.90 entry must not reject the wallet: %v", res.FailedRules())
	}
	if res.Metrics.Entries != 40 {
		t.Errorf("counted entries = %d want 40", res.Metrics.Entries)
	}
	if res.Metrics.ProfitAllTime != profitAll(in.Positions) {
		t.Errorf("all-time profit must include the excluded entry")
	}
}

// --- B. Disqualifiers --------------------------------------------------------

func TestRuleMarketMakerBoundaries(t *testing.T) {
	cfg := defaultSharpConfig()
	tests := []struct {
		name    string
		fs      fillStats
		resting float64
		reject  bool
	}{
		{"10 fills/bet is fine", fillStats{Fills: 100, TradesPerBet: 10}, 0, false},
		{"just over 10 fills/bet", fillStats{Fills: 100, TradesPerBet: 10.01}, 0, true},
		{"resting 50% + both sides", fillStats{Fills: 100, TradesPerBet: 1, BothSides: 1}, 0.50, true},
		{"resting 49.9% + both sides", fillStats{Fills: 100, TradesPerBet: 1, BothSides: 1}, 0.499, false},
		{"resting 50%, one-sided, 99 fills/day", fillStats{Fills: 100, TradesPerBet: 1, PerDay: 99.9}, 0.50, false},
		{"resting 50%, one-sided, 100 fills/day", fillStats{Fills: 100, TradesPerBet: 1, PerDay: 100}, 0.50, true},
		{"100 fills/day alone is not a maker", fillStats{Fills: 100, TradesPerBet: 1, PerDay: 150}, 0.10, false},
		{"both sides alone is not a maker", fillStats{Fills: 100, TradesPerBet: 1, BothSides: 50}, 0.10, false},
	}
	for _, tt := range tests {
		if got := !ruleMarketMaker(cfg, tt.fs, tt.resting).Pass; got != tt.reject {
			t.Errorf("%s: reject=%v want %v", tt.name, got, tt.reject)
		}
	}
	cfg.MMBothSidesMarkets = 5 // configurable, per the spec's missing threshold
	if !ruleMarketMaker(cfg, fillStats{Fills: 100, TradesPerBet: 1, BothSides: 4}, 0.6).Pass {
		t.Error("both_sides threshold must be configurable")
	}
}

func TestRuleBotBoundaries(t *testing.T) {
	cfg := defaultSharpConfig()
	tests := []struct {
		name   string
		fs     fillStats
		reject bool
	}{
		{"200 fills/day ok", fillStats{Fills: 500, PerDay: 200}, false},
		{"200.01 fills/day", fillStats{Fills: 500, PerDay: 200.01}, true},
		{"49.9% short crypto ok", fillStats{Fills: 500, ShortCrypto: 0.499}, false},
		{"50% short crypto", fillStats{Fills: 500, ShortCrypto: 0.50}, true},
	}
	for _, tt := range tests {
		if got := !ruleBot(cfg, tt.fs).Pass; got != tt.reject {
			t.Errorf("%s: reject=%v want %v", tt.name, got, tt.reject)
		}
	}
}

func TestComputeFillStats(t *testing.T) {
	day := int64(86400)
	fills := []Trade{
		{ConditionID: "m1", TokenID: "yes1", Side: "BUY", Timestamp: 10 * day, Slug: "btc-updown-5m-1"},
		{ConditionID: "m1", TokenID: "no1", Side: "BUY", Timestamp: 10*day + 5, Slug: "btc-updown-5m-1"},
		{ConditionID: "m2", TokenID: "yes2", Side: "BUY", Timestamp: 10*day + 9, Slug: "eth-updown-15m-2"},
		{ConditionID: "m2", TokenID: "yes2", Side: "SELL", Timestamp: 12 * day, Slug: "eth-updown-15m-2"},
		{ConditionID: "m3", TokenID: "yes3", Side: "BUY", Timestamp: 12*day + 1, Slug: "will-x-win"},
	}
	fs := computeFillStats(fills)
	if fs.Fills != 5 || fs.Markets != 3 || fs.ActiveDays != 2 {
		t.Fatalf("counts wrong: %+v", fs)
	}
	if fs.PerDay != 2.5 { // 5 fills over 2 days with trades, not the whole window
		t.Errorf("PerDay = %v want 2.5", fs.PerDay)
	}
	if math.Abs(fs.TradesPerBet-5.0/3.0) > 1e-12 {
		t.Errorf("TradesPerBet = %v", fs.TradesPerBet)
	}
	if fs.BothSides != 2 { // m1 both tokens, m2 both BUY and SELL
		t.Errorf("BothSides = %d want 2", fs.BothSides)
	}
	if math.Abs(fs.ShortCrypto-0.8) > 1e-12 {
		t.Errorf("ShortCrypto = %v want 0.8", fs.ShortCrypto)
	}
	if (computeFillStats(nil) != fillStats{}) {
		t.Error("no fills must give zero stats")
	}
}

func TestRestingShare(t *testing.T) {
	for _, tt := range []struct {
		all, taker int
		want       float64
	}{{100, 100, 0}, {100, 50, 0.5}, {100, 0, 1}, {0, 0, 0}, {10, 20, 0}} {
		if got := restingShare(tt.all, tt.taker); math.Abs(got-tt.want) > 1e-12 {
			t.Errorf("restingShare(%d,%d)=%v want %v", tt.all, tt.taker, got, tt.want)
		}
	}
}

func hedgePositions(hedgedMarkets, totalMarkets int) []SharpPosition {
	var ps []SharpPosition
	for i := 0; i < totalMarkets; i++ {
		id := string(rune('a' + i))
		ps = append(ps, SharpPosition{TokenID: "yes-" + id, ConditionID: id, Invested: 10})
		if i < hedgedMarkets {
			ps = append(ps, SharpPosition{TokenID: "no-" + id, ConditionID: id, Invested: 10})
		}
	}
	return ps
}

func TestRuleHedgerBoundary(t *testing.T) {
	cfg := defaultSharpConfig() // reject when both sides bought in >= 50% of markets
	for _, tt := range []struct {
		hedged, total int
		reject        bool
	}{{1, 3, false}, {1, 2, true}, {2, 4, true}, {2, 5, false}, {5, 5, true}, {0, 5, false}} {
		if got := !ruleHedger(cfg, hedgePositions(tt.hedged, tt.total)).Pass; got != tt.reject {
			t.Errorf("%d/%d: reject=%v want %v", tt.hedged, tt.total, got, tt.reject)
		}
	}
	if r := ruleHedger(cfg, nil); !r.Missing {
		t.Error("no positions must be Missing")
	}
}

func sniperEntries(near, far int) []SharpPosition {
	var es []SharpPosition
	for i := 0; i < near+far; i++ {
		e := entry(string(rune('a'+i)), 0.5, 1, 10, 1)
		lead := 61 * time.Minute // far
		if i < near {
			lead = 60 * time.Minute // exactly on the boundary: counts as near
		}
		e.FirstEntryAt = e.CloseTime.Add(-lead).Unix()
		es = append(es, e)
	}
	return es
}

func TestRuleSniperBoundary(t *testing.T) {
	cfg := defaultSharpConfig() // reject when > 50% of entries within 60 minutes of close
	for _, tt := range []struct {
		near, far int
		reject    bool
	}{{2, 2, false}, {3, 2, true}, {1, 3, false}, {51, 49, true}, {50, 50, false}} {
		if got := !ruleSniper(cfg, sniperEntries(tt.near, tt.far)).Pass; got != tt.reject {
			t.Errorf("%d near/%d far: reject=%v want %v", tt.near, tt.far, got, tt.reject)
		}
	}
}

func TestSniperWindowEdge(t *testing.T) {
	e60 := sniperEntries(1, 0)
	e61 := sniperEntries(0, 1)
	if s, _ := sniperShare(e60, time.Hour); s != 1 {
		t.Errorf("60 min before close must count as within the window, share=%v", s)
	}
	if s, _ := sniperShare(e61, time.Hour); s != 0 {
		t.Errorf("61 min before close must not count, share=%v", s)
	}
}

func TestRuleSniperWithoutTimingIsMissing(t *testing.T) {
	e := entry("a", 0.5, 1, 10, 1) // FirstEntryAt = 0
	if r := ruleSniper(defaultSharpConfig(), []SharpPosition{e}); !r.Missing || r.Pass {
		t.Errorf("no entry timing must be Missing: %+v", r)
	}
}

func TestRuleConcentrationBoundary(t *testing.T) {
	cfg := defaultSharpConfig() // reject when one trade or market makes >= 50% of profit
	mk := func(pnls ...float64) []SharpPosition {
		var ps []SharpPosition
		for i, p := range pnls {
			ps = append(ps, SharpPosition{TokenID: "t" + string(rune('a'+i)), ConditionID: "c" + string(rune('a'+i)), PnL: p})
		}
		return ps
	}
	tests := []struct {
		name   string
		ps     []SharpPosition
		reject bool
	}{
		{"exactly 50% from one trade", mk(50, 25, 25), true},
		{"49% from one trade", mk(49, 26, 25), false},
		{"spread evenly", mk(25, 25, 25, 25), false},
		{"large win offset by a loss still counts vs net profit", mk(100, -50), true},
	}
	for _, tt := range tests {
		if got := !ruleConcentration(cfg, tt.ps).Pass; got != tt.reject {
			t.Errorf("%s: reject=%v want %v", tt.name, got, tt.reject)
		}
	}
	// One market made of several smaller trades.
	ps := mk(40, 30, 30)
	ps[1].ConditionID, ps[2].ConditionID = "same", "same" // market total 60 of 100
	if ruleConcentration(cfg, ps).Pass {
		t.Error("one market >= 50% of profit must reject even if no single trade is")
	}
	// Unprofitable wallets have nothing to concentrate (rule A rejects them).
	if !ruleConcentration(cfg, mk(-10, -20)).Pass {
		t.Error("net-losing wallet: concentration is n/a")
	}
}

func TestRuleInactiveBoundary(t *testing.T) {
	cfg := defaultSharpConfig() // reject when no trade for 14 days
	d14 := 14 * 24 * time.Hour
	for _, tt := range []struct {
		name   string
		last   int64
		reject bool
	}{
		{"traded a second inside 14 days", testNow.Add(-d14 + time.Second).Unix(), false},
		{"traded exactly 14 days ago", testNow.Add(-d14).Unix(), true},
		{"traded 15 days ago", testNow.Add(-15 * 24 * time.Hour).Unix(), true},
		{"traded just now", testNow.Unix(), false},
		{"no trades found", 0, true},
	} {
		if got := !ruleInactive(cfg, testNow, tt.last).Pass; got != tt.reject {
			t.Errorf("%s: reject=%v want %v", tt.name, got, tt.reject)
		}
	}
}

func TestRuleRebateFarmerBoundary(t *testing.T) {
	for _, tt := range []struct {
		name            string
		rebates, profit float64
		reject          bool
	}{
		{"no rebates", 0, 10, false},
		{"rebates just under profit", 9.99, 10, false},
		{"rebates equal profit", 10, 10, true},
		{"rebates exceed profit", 11, 10, true},
		{"rebates with trading loss", 1, -50, true},
		{"no rebates, losing", 0, -50, false},
	} {
		if got := !ruleRebateFarmer(tt.rebates, tt.profit).Pass; got != tt.reject {
			t.Errorf("%s: reject=%v want %v", tt.name, got, tt.reject)
		}
	}
}

// --- C. Supporting signals -----------------------------------------------------

func TestSignalCLV(t *testing.T) {
	for _, tt := range []struct {
		name  string
		clv   []float64
		known bool
		want  bool
	}{
		{"positive mean", []float64{0.1, -0.05}, true, true},
		{"zero mean", []float64{0.05, -0.05}, true, false},
		{"negative mean", []float64{-0.1}, true, false},
		{"unavailable", nil, false, false},
		{"known but empty", nil, true, false},
	} {
		if got := signalCLV(tt.clv, tt.known).Pass; got != tt.want {
			t.Errorf("%s: %v want %v", tt.name, got, tt.want)
		}
	}
}

func TestSignalLimitOrdersBoundary(t *testing.T) {
	cfg := defaultSharpConfig() // >= 25%
	for _, tt := range []struct {
		share float64
		want  bool
	}{{0.2499, false}, {0.25, true}, {0.9, true}} {
		if got := signalLimitOrders(cfg, tt.share).Pass; got != tt.want {
			t.Errorf("share=%v got %v want %v", tt.share, got, tt.want)
		}
	}
}

func TestSignalNiche(t *testing.T) {
	cfg := defaultSharpConfig() // top non-generic category >= 60% of markets
	mk := func(inTag, other int, tag string) ([]SharpPosition, []CategoryStat) {
		var es []SharpPosition
		for i := 0; i < inTag+other; i++ {
			e := entry(string(rune('a'+i)), 0.5, 1, 10, 1)
			if i < inTag {
				e.Tags = []string{tag}
			} else {
				e.Tags = []string{"other-" + string(rune('a'+i))}
			}
			es = append(es, e)
		}
		return es, categoryStats(cfg, es)
	}
	for _, tt := range []struct {
		name         string
		inTag, other int
		tag          string
		want         bool
	}{
		{"60% in a specific tag", 6, 4, "nba", true},
		{"59% in a specific tag", 59, 41, "nba", false},
		{"all in a generic tag", 10, 0, "politics", false},
	} {
		es, cats := mk(tt.inTag, tt.other, tt.tag)
		if got := signalNiche(cfg, es, cats).Pass; got != tt.want {
			t.Errorf("%s: %v want %v", tt.name, got, tt.want)
		}
	}
}

func TestSignalContestedBoundary(t *testing.T) {
	cfg := defaultSharpConfig() // 60% of entries priced 0.20-0.80
	mk := func(in, out int) []SharpPosition {
		var es []SharpPosition
		for i := 0; i < in; i++ {
			es = append(es, entry(string(rune('a'+i)), 0.20, 1, 1, 0)) // lo edge counts
		}
		for i := 0; i < out; i++ {
			es = append(es, entry(string(rune('A'+i)), 0.81, 1, 1, 0))
		}
		return es
	}
	if !signalContested(cfg, mk(6, 4)).Pass {
		t.Error("60% contested must pass")
	}
	if signalContested(cfg, mk(59, 41)).Pass {
		t.Error("59% contested must fail")
	}
	hi := entry("z", 0.80, 1, 1, 0)
	if !signalContested(cfg, []SharpPosition{hi}).Pass {
		t.Error("0.80 is inside the contested band")
	}
}

func TestSignalWeekly(t *testing.T) {
	cfg := defaultSharpConfig() // > 50% of >= 4 active weeks profitable
	week := int64(7 * 86400)
	mk := func(pnls ...float64) []SharpPosition {
		var es []SharpPosition
		for i, p := range pnls {
			e := entry(string(rune('a'+i)), 0.5, 1, 10, p)
			e.CloseTime = time.Unix(int64(1000+i)*week+3600, 0)
			es = append(es, e)
		}
		return es
	}
	for _, tt := range []struct {
		name string
		pnls []float64
		want bool
	}{
		{"3 of 4 weeks up", []float64{1, 1, 1, -1}, true},
		{"2 of 4 weeks up is not more than half", []float64{1, 1, -1, -1}, false},
		{"only 3 active weeks", []float64{1, 1, 1}, false},
		{"zero-profit week is not a win", []float64{1, 1, 0, 0}, false},
	} {
		if got := signalWeekly(cfg, mk(tt.pnls...)).Pass; got != tt.want {
			t.Errorf("%s: %v want %v", tt.name, got, tt.want)
		}
	}
}

func TestSupportingSignalsNeverBlockSave(t *testing.T) {
	cfg := defaultSharpConfig()
	in := goodSharpInputs()
	in.CLV, in.CLVKnown = nil, false // C signal missing
	in.TakerFills = len(in.Fills)    // no limit orders
	res := EvaluateSharp(cfg, in)
	if !res.Qualifies {
		t.Fatalf("missing C signals must not block: %v", res.FailedRules())
	}
	if res.Score < 0 || res.Score > 5 || len(res.C) != 5 {
		t.Errorf("score %d with %d signals", res.Score, len(res.C))
	}
	// Score counts exactly the signals that are on.
	on := 0
	for _, c := range res.C {
		if c.Pass {
			on++
		}
	}
	if on != res.Score {
		t.Errorf("score %d != signals on %d", res.Score, on)
	}
}

// --- Wiring: every rule can reject through EvaluateSharp -----------------------

// goodSharpInputs builds a wallet that passes everything: 40 resolved entries
// at 0.40 in one niche category (28 winners), spread over time, steady fills.
func goodSharpInputs() SharpInputs {
	var ps []SharpPosition
	for i := 0; i < 40; i++ {
		closeAt := testNow.Add(-time.Duration(25*24-i*12) * time.Hour) // every 12h, last ~5 days ago
		win := i%10 != 3 && i%10 != 6 && i%10 != 9                     // 3 losses per 10 -> 28 wins
		outcome, pnl := 0.0, -100.0
		if win {
			outcome, pnl = 1, 150
		}
		id := string(rune('a'+i%26)) + string(rune('a'+i/26))
		ps = append(ps, SharpPosition{
			TokenID: "tok-" + id, ConditionID: "cond-" + id, Slug: "will-" + id,
			Tags: []string{"nba"}, AvgPrice: 0.4, Invested: 100, PnL: pnl,
			Resolved: true, Outcome: outcome,
			FirstEntryAt: closeAt.Add(-48 * time.Hour).Unix(), LastEventAt: closeAt.Unix(),
			CloseTime: closeAt,
		})
	}
	var fills []Trade
	for d := 0; d < 10; d++ {
		for k := 0; k < 3; k++ {
			id := string(rune('a'+d)) + string(rune('a'+k))
			fills = append(fills, Trade{
				ConditionID: "f-" + id, TokenID: "ft-" + id, Side: "BUY", Slug: "will-" + id,
				Timestamp: testNow.Add(-time.Duration(d+1)*24*time.Hour + time.Duration(k)*time.Minute).Unix(),
			})
		}
	}
	return SharpInputs{
		Now: testNow, Positions: ps, Fills: fills, TakerFills: 30, LastTradeAt: fills[0].Timestamp,
		CLV: []float64{0.05, 0.02}, CLVKnown: true,
	}
}

func TestGoodWalletQualifies(t *testing.T) {
	res := EvaluateSharp(defaultSharpConfig(), goodSharpInputs())
	if !res.Qualifies {
		t.Fatalf("baseline wallet must qualify; failed: %v", res.FailedRules())
	}
	if len(res.A) != 8 || len(res.B) != 7 {
		t.Errorf("rule counts A=%d B=%d, want 8 and 7", len(res.A), len(res.B))
	}
	if res.Metrics.Entries != 40 || res.Metrics.WinRate != 0.7 {
		t.Errorf("metrics: %+v", res.Metrics)
	}
}

func TestEveryRuleRejectsThroughEvaluate(t *testing.T) {
	cfg := defaultSharpConfig()
	tests := []struct {
		rule   string
		mutate func(in *SharpInputs)
	}{
		{"resolved_entries", func(in *SharpInputs) { in.Positions = in.Positions[:29] }},
		{"edge", func(in *SharpInputs) {
			for i := range in.Positions {
				in.Positions[i].Outcome = 0
			}
		}},
		{"z_test", func(in *SharpInputs) { // tiny positive edge, not significant
			for i := range in.Positions {
				in.Positions[i].Outcome = 0
				if i%5 < 2 {
					in.Positions[i].Outcome = 1
				}
				in.Positions[i].AvgPrice = 0.39
			}
		}},
		{"roi", func(in *SharpInputs) {
			for i := range in.Positions {
				in.Positions[i].PnL = 1
			}
		}},
		{"max_drawdown", func(in *SharpInputs) { // all losses first, then the wins
			for i := range in.Positions {
				in.Positions[i].PnL = 150
				if i < 12 {
					in.Positions[i].PnL = -100
				}
			}
		}},
		{"profit_90d", func(in *SharpInputs) {
			for i := range in.Positions {
				in.Positions[i].LastEventAt = testNow.Add(-200 * 24 * time.Hour).Unix()
			}
		}},
		{"profit_all_time", func(in *SharpInputs) {
			in.Positions = append(in.Positions, SharpPosition{TokenID: "open-loser", ConditionID: "open", Invested: 1, PnL: -1e6, LastEventAt: testNow.Unix()})
		}},
		{"category_record", func(in *SharpInputs) {
			for i := range in.Positions {
				in.Positions[i].Tags = []string{"t" + string(rune('a'+i%4))}
			}
		}},
		{"market_maker", func(in *SharpInputs) {
			in.TakerFills = 0
			in.Fills[0].Side = "SELL"
			in.Fills[0].ConditionID = in.Fills[1].ConditionID
		}},
		{"bot", func(in *SharpInputs) {
			for i := range in.Fills {
				in.Fills[i].Slug = "btc-updown-5m-" + in.Fills[i].ConditionID
			}
		}},
		{"hedger", func(in *SharpInputs) {
			for i := 0; i < 20; i++ {
				p := in.Positions[i]
				p.TokenID += "-other"
				p.PnL = 0
				in.Positions = append(in.Positions, p)
			}
		}},
		{"sniper", func(in *SharpInputs) {
			for i := range in.Positions {
				in.Positions[i].FirstEntryAt = in.Positions[i].CloseTime.Add(-10 * time.Minute).Unix()
			}
		}},
		{"concentration", func(in *SharpInputs) {
			for i := range in.Positions {
				in.Positions[i].PnL = 1
			}
			in.Positions[0].PnL = 1000
		}},
		{"inactive", func(in *SharpInputs) { in.LastTradeAt = testNow.Add(-15 * 24 * time.Hour).Unix() }},
		{"rebate_farmer", func(in *SharpInputs) { in.RebateUSD = 1e9 }},
	}
	for _, tt := range tests {
		in := goodSharpInputs()
		tt.mutate(&in)
		res := EvaluateSharp(cfg, in)
		if res.Qualifies {
			t.Errorf("%s: wallet still qualifies", tt.rule)
			continue
		}
		var failed []string
		for _, r := range append(append([]RuleResult(nil), res.A...), res.B...) {
			if !r.Pass {
				failed = append(failed, r.Name)
			}
		}
		if !strings.Contains(" "+strings.Join(failed, " ")+" ", " "+tt.rule+" ") && !(tt.rule == "profit_90d" && strings.Contains(strings.Join(failed, " "), "profit_90d")) {
			t.Errorf("%s: rule did not fire; failed = %v", tt.rule, failed)
		}
	}
}

func TestMissingDataFailsClosed(t *testing.T) {
	cfg := defaultSharpConfig()
	// No positions, no fills: nothing can be shown, so nothing is saved.
	if res := EvaluateSharp(cfg, SharpInputs{Now: testNow}); res.Qualifies {
		t.Error("empty inputs must not qualify")
	}
	// Entries without timing leave the sniper rule unevaluable -> fail closed.
	in := goodSharpInputs()
	for i := range in.Positions {
		in.Positions[i].FirstEntryAt = 0
	}
	res := EvaluateSharp(cfg, in)
	if res.Qualifies {
		t.Error("unevaluable sniper rule must fail closed")
	}
	if r := find(res.B, "sniper"); !r.Missing {
		t.Errorf("sniper should be flagged Missing: %+v", r)
	}
}

func TestThresholdsComeFromConfig(t *testing.T) {
	cfg := defaultSharpConfig()
	cfg.MinResolved = 41 // baseline wallet has 40
	if EvaluateSharp(cfg, goodSharpInputs()).Qualifies {
		t.Error("min_resolved must be honoured from config")
	}
	cfg = defaultSharpConfig()
	cfg.InactiveDays = 1
	in := goodSharpInputs()
	in.LastTradeAt = testNow.Add(-2 * 24 * time.Hour).Unix()
	if EvaluateSharp(cfg, in).Qualifies {
		t.Error("inactive_days must be honoured from config")
	}
}

func TestDefaultThresholdsMatchSpec(t *testing.T) {
	c := defaultSharpConfig()
	checks := map[string]bool{
		"min_resolved 30":      c.MinResolved == 30,
		"min_edge 0":           c.MinEdge == 0,
		"p 0.01":               c.MaxPValue == 0.01,
		"roi 5%":               c.MinROI == 0.05,
		"drawdown 25%":         c.MaxDrawdown == 0.25,
		"category 20 markets":  c.CategoryMinMarkets == 20,
		"category $500":        c.CategoryMinAtRisk == 500,
		"entry cap 0.90":       c.MaxEntryPrice == 0.90,
		"mm trades per bet 10": c.MMTradesPerBet == 10,
		"mm resting 50%":       c.MMRestingShare == 0.5,
		"mm fills/day 100":     c.MMFillsPerDay == 100,
		"bot fills/day 200":    c.BotFillsPerDay == 200,
		"bot short-crypto 50%": c.BotShortCryptoShare == 0.5,
		"hedger 50%":           c.HedgerShare == 0.5,
		"sniper 50% / 60min":   c.SniperShare == 0.5 && c.SniperWindowMinutes == 60,
		"concentration 50%":    c.ConcentrationShare == 0.5,
		"inactive 14d":         c.InactiveDays == 14,
		"profit window 90d":    c.ProfitWindowDays == 90,
	}
	for name, ok := range checks {
		if !ok {
			t.Errorf("default does not match spec: %s", name)
		}
	}
}
