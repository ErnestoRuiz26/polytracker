package main

// sharp.go — the sharp-wallet filter. Pure functions only (stdlib, no I/O):
// give EvaluateSharp the data gathered by sharp_fetch.go and it returns the
// verdict plus the per-rule evidence.
//
//	A. Required — every rule must pass.
//	B. Disqualifiers — any one rejects the wallet.
//	C. Supporting signals — a 0-5 score; never blocks a save.
//
// A rule whose data is missing is marked Missing and fails closed: a wallet is
// only saved when every A and B rule was actually evaluated and passed.

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Inputs
// ---------------------------------------------------------------------------

// SharpPosition is one outcome-token position of the wallet, joined with the
// Gamma market data that says whether (and how) the market settled.
type SharpPosition struct {
	TokenID      string
	ConditionID  string
	Slug         string
	Tags         []string // lowercase labels
	AvgPrice     float64
	Invested     float64 // avg_price x total_size
	PnL          float64 // total_pnl (realized + unrealized)
	Resolved     bool    // market closed and settled
	Outcome      float64 // settlement price of this token (1 win, 0 loss, 0.5 void); valid when Resolved
	FirstEntryAt int64   // epoch seconds, 0 unknown
	LastEventAt  int64   // epoch seconds, 0 unknown
	CloseTime    time.Time
}

// SharpInputs is everything EvaluateSharp needs about one wallet.
type SharpInputs struct {
	Now       time.Time
	Positions []SharpPosition // every status, deduped by token

	// Fills is every fill (taker_only=false) inside the lookback window and
	// TakerFills the taker-only rows over the same window; their ratio gives
	// the resting-fill share. LastTradeAt is the newest fill (0 = none).
	Fills       []Trade
	TakerFills  int
	LastTradeAt int64

	// RebateUSD is the sum of MAKER_REBATE, TAKER_REBATE and REWARD activity.
	RebateUSD float64

	// CLV holds (closing price - entry price) for a sample of counted entries.
	// CLVKnown is false when the closing lines could not be fetched.
	CLV      []float64
	CLVKnown bool

	// Truncated is set when a history cap cut the data short. The wallet is
	// still judged on what was fetched; the flag is recorded on the entry.
	Truncated bool
}

// ---------------------------------------------------------------------------
// Results
// ---------------------------------------------------------------------------

// RuleResult is the outcome of one rule. Missing means the data to evaluate it
// was not available, which counts as a failure.
type RuleResult struct {
	Name    string  `json:"name"`
	Pass    bool    `json:"pass"`
	Missing bool    `json:"missing,omitempty"`
	Value   float64 `json:"value"`
	Detail  string  `json:"detail"`
}

// CategoryStat summarizes the wallet's counted entries in one category tag.
type CategoryStat struct {
	Tag     string  `json:"tag"`
	Markets int     `json:"markets"`
	Entries int     `json:"entries"`
	Wins    int     `json:"wins"`
	WinRate float64 `json:"winRate"`
	AtRisk  float64 `json:"atRisk"`
}

// SharpMetrics are the headline numbers behind the verdict.
type SharpMetrics struct {
	Entries        int     `json:"entries"` // counted resolved entries
	Edge           float64 `json:"edge"`
	Z              float64 `json:"z"`
	PValue         float64 `json:"pValue"`
	ROI            float64 `json:"roi"`
	MaxDrawdown    float64 `json:"maxDrawdown"`
	ProfitWindow   float64 `json:"profitWindow"`
	ProfitAllTime  float64 `json:"profitAllTime"`
	Fills          int     `json:"fills"`
	FillsPerDay    float64 `json:"fillsPerDay"`
	TradesPerBet   float64 `json:"tradesPerBet"`
	RestingShare   float64 `json:"restingShare"`
	RebateUSD      float64 `json:"rebateUsd"`
	TopCategory    string  `json:"topCategory,omitempty"`
	WinRate        float64 `json:"winRate"` // over counted entries
	PositionsTotal int     `json:"positions"`
}

// SharpResult is the full evaluation of a wallet.
type SharpResult struct {
	Qualifies  bool           `json:"qualifies"`
	A          []RuleResult   `json:"required"`
	B          []RuleResult   `json:"disqualifiers"`
	C          []RuleResult   `json:"signals"`
	Score      int            `json:"score"` // 0-5, number of C signals met
	Metrics    SharpMetrics   `json:"metrics"`
	Categories []CategoryStat `json:"categories"`
	Truncated  bool           `json:"truncated,omitempty"`
}

// FailedRules lists "name: detail" for every A rule that failed and every B
// rule that tripped (or could not be evaluated).
func (r SharpResult) FailedRules() []string {
	var out []string
	for _, x := range r.A {
		if !x.Pass {
			out = append(out, x.Name+": "+x.Detail)
		}
	}
	for _, x := range r.B {
		if !x.Pass {
			out = append(out, x.Name+": "+x.Detail)
		}
	}
	return out
}

func passed(name string, ok bool, v float64, format string, args ...any) RuleResult {
	return RuleResult{Name: name, Pass: ok, Value: v, Detail: fmt.Sprintf(format, args...)}
}

func missing(name, why string) RuleResult {
	return RuleResult{Name: name, Pass: false, Missing: true, Detail: "insufficient data: " + why}
}

// ---------------------------------------------------------------------------
// Counting entries
// ---------------------------------------------------------------------------

// countedEntries returns the resolved positions that count toward the record.
// Entries priced at or above MaxEntryPrice are excluded (not disqualifying),
// as are entries with no cost basis.
func countedEntries(cfg SharpConfig, ps []SharpPosition) []SharpPosition {
	var out []SharpPosition
	for _, p := range ps {
		if !p.Resolved || p.Invested <= 0 || p.AvgPrice <= 0 {
			continue
		}
		if p.AvgPrice >= cfg.MaxEntryPrice {
			continue
		}
		out = append(out, p)
	}
	return out
}

// closeUnix is when a resolved entry's P&L is booked: the market close, else
// the position's last event.
func closeUnix(p SharpPosition) int64 {
	if !p.CloseTime.IsZero() {
		return p.CloseTime.Unix()
	}
	return p.LastEventAt
}

// ---------------------------------------------------------------------------
// A. Required rules
// ---------------------------------------------------------------------------

// ruleResolvedEntries: counted entries >= MinResolved.
func ruleResolvedEntries(cfg SharpConfig, n int) RuleResult {
	return passed("resolved_entries", n >= cfg.MinResolved, float64(n),
		"%d resolved entries (need >= %d)", n, cfg.MinResolved)
}

// meanEdge is mean(outcome - entry price) over the entries; ok is false when
// there are none.
func meanEdge(es []SharpPosition) (float64, bool) {
	if len(es) == 0 {
		return 0, false
	}
	var sum float64
	for _, e := range es {
		sum += e.Outcome - e.AvgPrice
	}
	return sum / float64(len(es)), true
}

// ruleEdge: edge > MinEdge.
func ruleEdge(cfg SharpConfig, es []SharpPosition) RuleResult {
	edge, ok := meanEdge(es)
	if !ok {
		return missing("edge", "no resolved entries")
	}
	return passed("edge", edge > cfg.MinEdge, edge, "edge %+.4f (need > %.4f)", edge, cfg.MinEdge)
}

// zTest returns z = sum(o-p)/sqrt(sum p(1-p)) and the one-sided p-value
// 0.5*erfc(z/sqrt2). ok is false when the variance is zero or there are no
// entries. Entries within one event are correlated, which flatters p.
func zTest(es []SharpPosition) (z, p float64, ok bool) {
	var num, variance float64
	for _, e := range es {
		num += e.Outcome - e.AvgPrice
		variance += e.AvgPrice * (1 - e.AvgPrice)
	}
	if len(es) == 0 || variance <= 0 {
		return 0, 1, false
	}
	z = num / math.Sqrt(variance)
	return z, 0.5 * math.Erfc(z/math.Sqrt2), true
}

// ruleZTest: one-sided p-value < MaxPValue.
func ruleZTest(cfg SharpConfig, es []SharpPosition) RuleResult {
	z, p, ok := zTest(es)
	if !ok {
		return missing("z_test", "no variance to test")
	}
	return passed("z_test", p < cfg.MaxPValue, p, "z=%.2f p=%.4f (need p < %.4f)", z, p, cfg.MaxPValue)
}

// roi is sum(P&L) / sum(cost) over the entries.
func roi(es []SharpPosition) (float64, bool) {
	var pnl, cost float64
	for _, e := range es {
		pnl += e.PnL
		cost += e.Invested
	}
	if cost <= 0 {
		return 0, false
	}
	return pnl / cost, true
}

// ruleROI: ROI > MinROI.
func ruleROI(cfg SharpConfig, es []SharpPosition) RuleResult {
	r, ok := roi(es)
	if !ok {
		return missing("roi", "no capital at risk")
	}
	return passed("roi", r > cfg.MinROI, r, "ROI %+.1f%% (need > %.1f%%)", r*100, cfg.MinROI*100)
}

// maxDrawdown is the worst peak-to-trough fall of cumulative P&L, divided by
// (peak P&L + peak capital deployed at one time). The images give no
// denominator; this one is the spec's suggestion. Entries are booked in close
// order. ok is false when the denominator is not positive.
func maxDrawdown(es []SharpPosition) (float64, bool) {
	if len(es) == 0 {
		return 0, false
	}
	sorted := append([]SharpPosition(nil), es...)
	sort.SliceStable(sorted, func(i, j int) bool { return closeUnix(sorted[i]) < closeUnix(sorted[j]) })

	// Peak capital: sweep entry (+invested) / close (-invested) events.
	type ev struct {
		t     int64
		delta float64
	}
	var evs []ev
	for _, e := range sorted {
		start, end := e.FirstEntryAt, closeUnix(e)
		if start <= 0 || end < start {
			start = end // unknown entry time: treat as deployed only at close
		}
		evs = append(evs, ev{start, e.Invested}, ev{end, -e.Invested})
	}
	sort.SliceStable(evs, func(i, j int) bool {
		if evs[i].t != evs[j].t {
			return evs[i].t < evs[j].t
		}
		return evs[i].delta < evs[j].delta // releases before new deployments
	})
	var cur, peakCap float64
	for _, e := range evs {
		cur += e.delta
		if cur > peakCap {
			peakCap = cur
		}
	}

	var cum, peak, worst float64
	for _, e := range sorted {
		cum += e.PnL
		if cum > peak {
			peak = cum
		}
		denom := peak + peakCap
		if denom <= 0 {
			continue
		}
		if dd := (peak - cum) / denom; dd > worst {
			worst = dd
		}
	}
	if peak+peakCap <= 0 {
		return 0, false
	}
	return worst, true
}

// ruleDrawdown: max drawdown <= MaxDrawdown.
func ruleDrawdown(cfg SharpConfig, es []SharpPosition) RuleResult {
	dd, ok := maxDrawdown(es)
	if !ok {
		return missing("max_drawdown", "no capital to measure against")
	}
	return passed("max_drawdown", dd <= cfg.MaxDrawdown, dd, "drawdown %.1f%% (need <= %.1f%%)", dd*100, cfg.MaxDrawdown*100)
}

// profitSince sums P&L of positions whose last activity is at/after since.
// P&L is a position's lifetime figure, so this is a position-level
// attribution of recent profit, including unrealized P&L on open positions.
func profitSince(ps []SharpPosition, since time.Time) float64 {
	var sum float64
	for _, p := range ps {
		if p.LastEventAt >= since.Unix() {
			sum += p.PnL
		}
	}
	return sum
}

// profitAll sums P&L over every position, open losers included.
func profitAll(ps []SharpPosition) float64 {
	var sum float64
	for _, p := range ps {
		sum += p.PnL
	}
	return sum
}

func ruleProfit(name string, v float64) RuleResult {
	return passed(name, v > 0, v, "profit $%+.2f (need > 0)", v)
}

// categoryStats groups counted entries by category tag (ignored tags dropped),
// most entries first.
func categoryStats(cfg SharpConfig, es []SharpPosition) []CategoryStat {
	ignored := toSet(cfg.IgnoredTags)
	type agg struct {
		markets map[string]struct{}
		entries int
		wins    int
		atRisk  float64
	}
	by := map[string]*agg{}
	for _, e := range es {
		for _, tag := range e.Tags {
			if _, skip := ignored[tag]; skip || tag == "" {
				continue
			}
			a := by[tag]
			if a == nil {
				a = &agg{markets: map[string]struct{}{}}
				by[tag] = a
			}
			a.markets[e.ConditionID] = struct{}{}
			a.entries++
			if e.PnL > 0 {
				a.wins++
			}
			a.atRisk += e.Invested
		}
	}
	out := make([]CategoryStat, 0, len(by))
	for tag, a := range by {
		s := CategoryStat{Tag: tag, Markets: len(a.markets), Entries: a.entries, Wins: a.wins, AtRisk: a.atRisk}
		if a.entries > 0 {
			s.WinRate = float64(a.wins) / float64(a.entries)
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Entries != out[j].Entries {
			return out[i].Entries > out[j].Entries
		}
		return out[i].Tag < out[j].Tag
	})
	return out
}

// ruleCategory: some one category has >= CategoryMinMarkets markets AND
// >= CategoryMinAtRisk dollars at risk.
func ruleCategory(cfg SharpConfig, cats []CategoryStat) RuleResult {
	best := ""
	for _, c := range cats {
		if c.Markets >= cfg.CategoryMinMarkets && c.AtRisk >= cfg.CategoryMinAtRisk {
			return passed("category_record", true, float64(c.Markets),
				"%q: %d markets, $%.0f at risk", c.Tag, c.Markets, c.AtRisk)
		}
		if best == "" {
			best = fmt.Sprintf("best is %q with %d markets, $%.0f", c.Tag, c.Markets, c.AtRisk)
		}
	}
	if best == "" {
		best = "no categorized entries"
	}
	return passed("category_record", false, 0, "need >= %d markets and >= $%.0f in one category (%s)",
		cfg.CategoryMinMarkets, cfg.CategoryMinAtRisk, best)
}

// ---------------------------------------------------------------------------
// B. Disqualifiers
// ---------------------------------------------------------------------------

var shortCryptoSlug = regexp.MustCompile(`(?i)updown-(5|15)m`)

// fillStats are the fills-based figures the market-maker and bot rules share.
type fillStats struct {
	Fills        int
	Markets      int
	ActiveDays   int
	PerDay       float64 // fills per active day
	TradesPerBet float64
	BothSides    int     // markets filled on both outcome tokens or both BUY and SELL
	ShortCrypto  float64 // share of fills in 5/15-minute crypto markets
}

func computeFillStats(fills []Trade) fillStats {
	s := fillStats{Fills: len(fills)}
	if len(fills) == 0 {
		return s
	}
	days := map[int64]struct{}{}
	type mk struct{ tokens, sides map[string]struct{} }
	markets := map[string]*mk{}
	short := 0
	for _, f := range fills {
		days[f.Timestamp/86400] = struct{}{}
		m := markets[f.ConditionID]
		if m == nil {
			m = &mk{tokens: map[string]struct{}{}, sides: map[string]struct{}{}}
			markets[f.ConditionID] = m
		}
		m.tokens[f.TokenID] = struct{}{}
		m.sides[strings.ToUpper(f.Side)] = struct{}{}
		if shortCryptoSlug.MatchString(f.Slug) {
			short++
		}
	}
	s.Markets = len(markets)
	s.ActiveDays = len(days)
	s.PerDay = float64(len(fills)) / float64(s.ActiveDays)
	s.TradesPerBet = float64(len(fills)) / float64(s.Markets)
	s.ShortCrypto = float64(short) / float64(len(fills))
	for _, m := range markets {
		if len(m.tokens) >= 2 || len(m.sides) >= 2 {
			s.BothSides++
		}
	}
	return s
}

// restingShare is 1 - taker rows / all rows over the same window.
func restingShare(allFills, takerFills int) float64 {
	if allFills <= 0 {
		return 0
	}
	share := 1 - float64(takerFills)/float64(allFills)
	if share < 0 {
		return 0
	}
	return share
}

// ruleMarketMaker rejects: > MMTradesPerBet fills per bet, OR (resting share
// >= MMRestingShare AND (both sides >= MMBothSidesMarkets OR fills/day >=
// MMFillsPerDay)).
func ruleMarketMaker(cfg SharpConfig, fs fillStats, resting float64) RuleResult {
	byVolume := fs.TradesPerBet > cfg.MMTradesPerBet
	restingHigh := resting >= cfg.MMRestingShare
	bothSides := fs.BothSides >= cfg.MMBothSidesMarkets
	busy := fs.PerDay >= cfg.MMFillsPerDay
	isMM := fs.Fills > 0 && (byVolume || (restingHigh && (bothSides || busy)))
	return passed("market_maker", !isMM, fs.TradesPerBet,
		"%.1f fills/bet (reject > %.0f); resting %.0f%% (>= %.0f%%), both-sides markets %d (>= %d), %.0f fills/day (>= %.0f)",
		fs.TradesPerBet, cfg.MMTradesPerBet, resting*100, cfg.MMRestingShare*100,
		fs.BothSides, cfg.MMBothSidesMarkets, fs.PerDay, cfg.MMFillsPerDay)
}

// ruleBot rejects: > BotFillsPerDay fills per active day, OR >=
// BotShortCryptoShare of fills in 5/15-minute crypto markets.
func ruleBot(cfg SharpConfig, fs fillStats) RuleResult {
	isBot := fs.PerDay > cfg.BotFillsPerDay || (fs.Fills > 0 && fs.ShortCrypto >= cfg.BotShortCryptoShare)
	return passed("bot", !isBot, fs.PerDay,
		"%.0f fills/day (reject > %.0f); %.0f%% in 5/15-min crypto (reject >= %.0f%%)",
		fs.PerDay, cfg.BotFillsPerDay, fs.ShortCrypto*100, cfg.BotShortCryptoShare*100)
}

// hedgerShare is the share of the wallet's markets in which it holds both
// outcome tokens.
func hedgerShare(ps []SharpPosition) (share float64, markets int) {
	tokens := map[string]map[string]struct{}{}
	for _, p := range ps {
		if p.ConditionID == "" || p.Invested <= 0 {
			continue
		}
		if tokens[p.ConditionID] == nil {
			tokens[p.ConditionID] = map[string]struct{}{}
		}
		tokens[p.ConditionID][p.TokenID] = struct{}{}
	}
	hedged := 0
	for _, t := range tokens {
		if len(t) >= 2 {
			hedged++
		}
	}
	if len(tokens) == 0 {
		return 0, 0
	}
	return float64(hedged) / float64(len(tokens)), len(tokens)
}

// ruleHedger rejects: both sides bought in >= HedgerShare of markets.
func ruleHedger(cfg SharpConfig, ps []SharpPosition) RuleResult {
	share, n := hedgerShare(ps)
	if n == 0 {
		return missing("hedger", "no positions")
	}
	return passed("hedger", share < cfg.HedgerShare, share,
		"both sides bought in %.0f%% of %d markets (reject >= %.0f%%)", share*100, n, cfg.HedgerShare*100)
}

// sniperShare is the share of counted entries first made within window of the
// market's close. Entries without timing are left out of the denominator.
func sniperShare(es []SharpPosition, window time.Duration) (share float64, timed int) {
	near := 0
	for _, e := range es {
		if e.FirstEntryAt <= 0 || e.CloseTime.IsZero() {
			continue
		}
		timed++
		if e.CloseTime.Unix()-e.FirstEntryAt <= int64(window.Seconds()) {
			near++
		}
	}
	if timed == 0 {
		return 0, 0
	}
	return float64(near) / float64(timed), timed
}

// ruleSniper rejects: > SniperShare of entries within the window before close.
func ruleSniper(cfg SharpConfig, es []SharpPosition) RuleResult {
	window := time.Duration(cfg.SniperWindowMinutes) * time.Minute
	share, timed := sniperShare(es, window)
	if timed == 0 {
		return missing("sniper", "no entry timing")
	}
	return passed("sniper", share <= cfg.SniperShare, share,
		"%.0f%% of %d entries within %d min of close (reject > %.0f%%)",
		share*100, timed, cfg.SniperWindowMinutes, cfg.SniperShare*100)
}

// concentration is the largest share of total profit made by one position
// ("one trade") or one market. total <= 0 yields ok=false: nothing to
// concentrate, and rule A already rejects an unprofitable wallet.
func concentration(ps []SharpPosition) (share float64, ok bool) {
	total := profitAll(ps)
	if total <= 0 {
		return 0, false
	}
	byMarket := map[string]float64{}
	var topPos float64
	for _, p := range ps {
		byMarket[p.ConditionID] += p.PnL
		if p.PnL > topPos {
			topPos = p.PnL
		}
	}
	top := topPos
	for _, v := range byMarket {
		if v > top {
			top = v
		}
	}
	return top / total, true
}

// ruleConcentration rejects: one trade or one market makes >= ConcentrationShare of profit.
func ruleConcentration(cfg SharpConfig, ps []SharpPosition) RuleResult {
	share, ok := concentration(ps)
	if !ok {
		return passed("concentration", true, 0, "no net profit to concentrate")
	}
	return passed("concentration", share < cfg.ConcentrationShare, share,
		"largest single trade/market is %.0f%% of profit (reject >= %.0f%%)", share*100, cfg.ConcentrationShare*100)
}

// ruleInactive rejects: no trade for InactiveDays (a gap of exactly that
// long counts). lastTrade is epoch seconds, 0 when no fill was found.
func ruleInactive(cfg SharpConfig, now time.Time, lastTrade int64) RuleResult {
	if lastTrade <= 0 {
		return passed("inactive", false, 0, "no trade in the last %d days", cfg.TradeLookbackDays)
	}
	idle := now.Sub(time.Unix(lastTrade, 0))
	limit := time.Duration(cfg.InactiveDays) * 24 * time.Hour
	return passed("inactive", idle < limit, idle.Hours()/24,
		"last trade %.1f days ago (reject >= %d)", idle.Hours()/24, cfg.InactiveDays)
}

// ruleRebateFarmer rejects: rebates > 0 and rebates >= trading profit.
func ruleRebateFarmer(rebates, tradingProfit float64) RuleResult {
	farmer := rebates > 0 && rebates >= tradingProfit
	return passed("rebate_farmer", !farmer, rebates,
		"rebates $%.2f vs trading profit $%+.2f (reject when rebates > 0 and >= profit)", rebates, tradingProfit)
}

// ---------------------------------------------------------------------------
// C. Supporting signals (never block a save)
// ---------------------------------------------------------------------------

func supportSignal(name string, on bool, v float64, format string, args ...any) RuleResult {
	return RuleResult{Name: name, Pass: on, Value: v, Detail: fmt.Sprintf(format, args...)}
}

func signalCLV(clv []float64, known bool) RuleResult {
	if !known || len(clv) == 0 {
		return supportSignal("positive_clv", false, 0, "closing lines unavailable")
	}
	var sum float64
	for _, c := range clv {
		sum += c
	}
	mean := sum / float64(len(clv))
	return supportSignal("positive_clv", mean > 0, mean, "mean CLV %+.4f over %d entries", mean, len(clv))
}

func signalLimitOrders(cfg SharpConfig, resting float64) RuleResult {
	return supportSignal("limit_orders", resting >= cfg.LimitOrderShare, resting,
		"%.0f%% resting fills (need >= %.0f%%)", resting*100, cfg.LimitOrderShare*100)
}

// signalNiche: one non-generic category holds >= NicheShare of the wallet's
// counted markets.
func signalNiche(cfg SharpConfig, es []SharpPosition, cats []CategoryStat) RuleResult {
	markets := map[string]struct{}{}
	for _, e := range es {
		markets[e.ConditionID] = struct{}{}
	}
	if len(markets) == 0 {
		return supportSignal("niche", false, 0, "no counted markets")
	}
	generic := toSet(cfg.GenericTags)
	for _, c := range cats { // most entries first
		if _, g := generic[c.Tag]; g {
			continue
		}
		share := float64(c.Markets) / float64(len(markets))
		return supportSignal("niche", share >= cfg.NicheShare, share,
			"%q holds %.0f%% of markets (need >= %.0f%%)", c.Tag, share*100, cfg.NicheShare*100)
	}
	return supportSignal("niche", false, 0, "only generic categories")
}

// signalContested: entries priced in [ContestedLo, ContestedHi], i.e. against
// a real counterparty rather than near-certain outcomes.
func signalContested(cfg SharpConfig, es []SharpPosition) RuleResult {
	if len(es) == 0 {
		return supportSignal("contested_prices", false, 0, "no entries")
	}
	in := 0
	for _, e := range es {
		if e.AvgPrice >= cfg.ContestedLo && e.AvgPrice <= cfg.ContestedHi {
			in++
		}
	}
	share := float64(in) / float64(len(es))
	return supportSignal("contested_prices", share >= cfg.ContestedShare, share,
		"%.0f%% of entries priced %.2f-%.2f (need >= %.0f%%)", share*100, cfg.ContestedLo, cfg.ContestedHi, cfg.ContestedShare*100)
}

// signalWeekly: more than WeeklyWinShare of active weeks (at least MinWeeks of
// them) are profitable.
func signalWeekly(cfg SharpConfig, es []SharpPosition) RuleResult {
	weeks := map[int64]float64{}
	for _, e := range es {
		t := closeUnix(e)
		if t <= 0 {
			continue
		}
		weeks[t/(7*86400)] += e.PnL
	}
	if len(weeks) < cfg.MinWeeks {
		return supportSignal("profitable_weeks", false, 0, "%d active weeks (need >= %d)", len(weeks), cfg.MinWeeks)
	}
	up := 0
	for _, v := range weeks {
		if v > 0 {
			up++
		}
	}
	share := float64(up) / float64(len(weeks))
	return supportSignal("profitable_weeks", share > cfg.WeeklyWinShare, share,
		"%d of %d weeks profitable (need > %.0f%%)", up, len(weeks), cfg.WeeklyWinShare*100)
}

// ---------------------------------------------------------------------------
// Evaluation
// ---------------------------------------------------------------------------

func toSet(xs []string) map[string]struct{} {
	m := make(map[string]struct{}, len(xs))
	for _, x := range xs {
		m[strings.ToLower(x)] = struct{}{}
	}
	return m
}

// EvaluateSharp runs every rule. Qualifies is true only when all A rules pass,
// no B rule trips, and none of them was Missing.
func EvaluateSharp(cfg SharpConfig, in SharpInputs) SharpResult {
	es := countedEntries(cfg, in.Positions)
	cats := categoryStats(cfg, es)
	fs := computeFillStats(in.Fills)
	resting := restingShare(len(in.Fills), in.TakerFills)
	windowStart := in.Now.Add(-time.Duration(cfg.ProfitWindowDays) * 24 * time.Hour)
	allProfit := profitAll(in.Positions)
	recent := profitSince(in.Positions, windowStart)

	res := SharpResult{Truncated: in.Truncated, Categories: cats}
	if len(res.Categories) > 8 {
		res.Categories = res.Categories[:8]
	}

	res.A = []RuleResult{
		ruleResolvedEntries(cfg, len(es)),
		ruleEdge(cfg, es),
		ruleZTest(cfg, es),
		ruleROI(cfg, es),
		ruleDrawdown(cfg, es),
		ruleProfit("profit_window", recent),
		ruleProfit("profit_all_time", allProfit),
		ruleCategory(cfg, cats),
	}
	res.A[5].Name = fmt.Sprintf("profit_%dd", cfg.ProfitWindowDays)

	res.B = []RuleResult{
		ruleMarketMaker(cfg, fs, resting),
		ruleBot(cfg, fs),
		ruleHedger(cfg, in.Positions),
		ruleSniper(cfg, es),
		ruleConcentration(cfg, in.Positions),
		ruleInactive(cfg, in.Now, in.LastTradeAt),
		ruleRebateFarmer(in.RebateUSD, allProfit),
	}

	res.C = []RuleResult{
		signalCLV(in.CLV, in.CLVKnown),
		signalLimitOrders(cfg, resting),
		signalNiche(cfg, es, cats),
		signalContested(cfg, es),
		signalWeekly(cfg, es),
	}
	for _, s := range res.C {
		if s.Pass {
			res.Score++
		}
	}

	res.Qualifies = true
	for _, r := range append(append([]RuleResult(nil), res.A...), res.B...) {
		if !r.Pass {
			res.Qualifies = false
		}
	}

	edge, _ := meanEdge(es)
	z, p, _ := zTest(es)
	r, _ := roi(es)
	dd, _ := maxDrawdown(es)
	wins := 0
	for _, e := range es {
		if e.PnL > 0 {
			wins++
		}
	}
	m := SharpMetrics{
		Entries: len(es), Edge: edge, Z: z, PValue: p, ROI: r, MaxDrawdown: dd,
		ProfitWindow: recent, ProfitAllTime: allProfit,
		Fills: fs.Fills, FillsPerDay: fs.PerDay, TradesPerBet: fs.TradesPerBet,
		RestingShare: resting, RebateUSD: in.RebateUSD, PositionsTotal: len(in.Positions),
	}
	if len(es) > 0 {
		m.WinRate = float64(wins) / float64(len(es))
	}
	if len(cats) > 0 {
		m.TopCategory = cats[0].Tag
	}
	res.Metrics = m
	return res
}
