package main

import (
	"testing"
	"time"
)

func sharpRecord() *SharpEntry {
	return &SharpEntry{
		Status: sharpStatusSharp, Score: 4,
		Signals: []string{"niche", "limit_orders"},
		Metrics: SharpMetrics{TopCategory: "nba"},
		Categories: []CategoryStat{
			{Tag: "nba", Entries: 120, Wins: 80, WinRate: 80.0 / 120.0},
		},
	}
}

func copyAlert(age time.Duration, liquidity float64, holdsOpposite *bool) (WhaleTrade, time.Time) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	return WhaleTrade{
		Trade:   WhaleTradeLeg{Timestamp: now.Add(-age).Unix(), Wallet: "0xw"},
		Market:  WhaleMarket{Liquidity: liquidity},
		Context: WhaleContext{WalletHoldsOpposite: holdsOpposite},
	}, now
}

func boolp(b bool) *bool { return &b }

func status(a CopyAssessment, rule string) string {
	for _, c := range a.Checks {
		if c.Rule == rule {
			return c.Status
		}
	}
	return "missing-rule"
}

func TestCopyAllPassIsCopy(t *testing.T) {
	alert, now := copyAlert(10*time.Second, 80000, boolp(false))
	a := assessCopy(defaultCopyConfig(), sharpRecord(), alert, now)
	if a.Verdict != copyVerdictCopy {
		t.Fatalf("verdict %s, checks %+v", a.Verdict, a.Checks)
	}
	if len(a.Guidance) != 2 {
		t.Errorf("guidance must carry the hold and information-source lines: %v", a.Guidance)
	}
}

func TestCopySignalAgeBoundary(t *testing.T) { // skip signals older than 45 seconds
	for _, tt := range []struct {
		age  time.Duration
		want string
	}{{44 * time.Second, checkPass}, {45 * time.Second, checkPass}, {45*time.Second + time.Second, checkFail}, {10 * time.Minute, checkFail}} {
		alert, now := copyAlert(tt.age, 80000, boolp(false))
		if got := status(assessCopy(defaultCopyConfig(), sharpRecord(), alert, now), "signal_age"); got != tt.want {
			t.Errorf("age %v: %s want %s", tt.age, got, tt.want)
		}
	}
}

func TestCopyLiquidityBoundary(t *testing.T) { // market liquidity >= $50k
	for _, tt := range []struct {
		liq  float64
		want string
	}{{49999.99, checkFail}, {50000, checkPass}, {50000.01, checkPass}, {0, checkUnknown}} {
		alert, now := copyAlert(time.Second, tt.liq, boolp(false))
		if got := status(assessCopy(defaultCopyConfig(), sharpRecord(), alert, now), "market_liquidity"); got != tt.want {
			t.Errorf("liq %v: %s want %s", tt.liq, got, tt.want)
		}
	}
}

func TestCopyCategoryWinRateBoundary(t *testing.T) { // >= 60% over >= 100 entries in one category
	for _, tt := range []struct {
		name    string
		entries int
		wins    int
		want    string
	}{
		{"60% over 100", 100, 60, checkPass},
		{"59% over 100", 100, 59, checkFail},
		{"99 entries at 70%", 99, 70, checkFail},
		{"100 entries at 70%", 100, 70, checkPass},
	} {
		e := sharpRecord()
		e.Categories = []CategoryStat{{Tag: "nba", Entries: tt.entries, Wins: tt.wins, WinRate: float64(tt.wins) / float64(tt.entries)}}
		alert, now := copyAlert(time.Second, 80000, boolp(false))
		if got := status(assessCopy(defaultCopyConfig(), e, alert, now), "category_win_rate"); got != tt.want {
			t.Errorf("%s: %s want %s", tt.name, got, tt.want)
		}
	}
}

func TestCopyNicheSpecialistNotVolumeLeader(t *testing.T) {
	e := sharpRecord()
	e.Signals = []string{"limit_orders"} // no niche signal
	alert, now := copyAlert(time.Second, 80000, boolp(false))
	a := assessCopy(defaultCopyConfig(), e, alert, now)
	if status(a, "niche_specialist") != checkFail || a.Verdict != copyVerdictSkip {
		t.Errorf("non-niche wallet must be skipped: %+v", a)
	}
}

func TestCopySkipsHedgeAndArb(t *testing.T) {
	alert, now := copyAlert(time.Second, 80000, boolp(true))
	a := assessCopy(defaultCopyConfig(), sharpRecord(), alert, now)
	if status(a, "not_hedging") != checkFail || a.Verdict != copyVerdictSkip {
		t.Errorf("wallet holding the opposite side must be skipped: %+v", a)
	}
	alert, now = copyAlert(time.Second, 80000, nil)
	if got := status(assessCopy(defaultCopyConfig(), sharpRecord(), alert, now), "not_hedging"); got != checkUnknown {
		t.Errorf("unknown positions lookup must be unknown, got %s", got)
	}
}

func TestCopyUnevaluatedWalletIsUnknownNotPass(t *testing.T) {
	alert, now := copyAlert(time.Second, 80000, boolp(false))
	a := assessCopy(defaultCopyConfig(), nil, alert, now)
	for _, rule := range []string{"sharp_wallet", "niche_specialist", "category_win_rate"} {
		if got := status(a, rule); got != checkUnknown {
			t.Errorf("%s = %s, want unknown for a wallet with no sharp evaluation", rule, got)
		}
	}
	if a.Verdict != copyVerdictUnknown {
		t.Errorf("verdict %s want UNKNOWN", a.Verdict)
	}
}

func TestCopyFailingSharpIsSkipped(t *testing.T) {
	e := sharpRecord()
	e.Status = sharpStatusFailing
	alert, now := copyAlert(time.Second, 80000, boolp(false))
	if a := assessCopy(defaultCopyConfig(), e, alert, now); a.Verdict != copyVerdictSkip {
		t.Errorf("failing sharp must not be copied: %s", a.Verdict)
	}
}

func TestCopyFailBeatsUnknown(t *testing.T) {
	alert, now := copyAlert(time.Hour, 0, nil) // stale + unknown liquidity + unknown hedge
	if a := assessCopy(defaultCopyConfig(), nil, alert, now); a.Verdict != copyVerdictSkip {
		t.Errorf("any failed check means SKIP, got %s", a.Verdict)
	}
}

func TestCopySizeIsShareOfOwnBankroll(t *testing.T) {
	cfg := defaultCopyConfig()
	cfg.BankrollUSD, cfg.CopyFraction = 5000, 0.02
	alert, now := copyAlert(time.Second, 80000, boolp(false))
	alert.Trade.USDValue = 250000 // the whale's size must not matter
	if got := assessCopy(cfg, sharpRecord(), alert, now).SuggestedSizeUSD; got != 100 {
		t.Errorf("size = %v want 100 (2%% of 5000)", got)
	}
	cfg.BankrollUSD = 0
	if got := assessCopy(cfg, sharpRecord(), alert, now).SuggestedSizeUSD; got != 0 {
		t.Errorf("no bankroll configured: size = %v want 0", got)
	}
}

func TestCopyGateDropsOnlyWhenEnabled(t *testing.T) {
	cfg := defaults()
	d := NewDetector(nil, cfg)
	alert, _ := copyAlert(time.Hour, 80000, boolp(false)) // stale -> SKIP
	a := alert
	if !d.applyCopyRules(&a) {
		t.Fatal("gate is off by default: alerts must never be dropped")
	}
	if a.Context.Copy == nil || a.Context.Copy.Verdict != copyVerdictSkip {
		t.Errorf("alert must still be annotated: %+v", a.Context.Copy)
	}
	cfg.Copy.Gate = true
	b := alert
	if d.applyCopyRules(&b) {
		t.Error("gate on + SKIP verdict must drop the alert")
	}
}

func TestDefaultCopyConfigMatchesSpec(t *testing.T) {
	c := defaultCopyConfig()
	if c.Gate || c.MinWinRate != 0.60 || c.MinTrades != 100 || c.MinLiquidity != 50000 || c.MaxSignalAge.Duration != 45*time.Second {
		t.Errorf("defaults diverge from spec: %+v", c)
	}
}
