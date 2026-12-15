package main

// copyrules.go — section D: the copy rules, applied to an alert (never to
// saving a wallet). assessCopy is pure; the detector calls it on every alert
// and attaches the result. By default alerts are only annotated; set
// copy.gate=true to drop alerts whose verdict is not COPY.

import (
	"fmt"
	"time"
)

// Copy verdicts and check statuses.
const (
	copyVerdictCopy    = "COPY"
	copyVerdictSkip    = "SKIP"
	copyVerdictUnknown = "UNKNOWN"

	checkPass    = "pass"
	checkFail    = "fail"
	checkUnknown = "unknown"
)

// CopyCheck is one section D rule applied to one alert.
type CopyCheck struct {
	Rule   string `json:"rule"`
	Status string `json:"status"` // pass | fail | unknown
	Detail string `json:"detail"`
}

// CopyAssessment is the section D read-out attached to an alert.
type CopyAssessment struct {
	Verdict          string      `json:"verdict"` // COPY (all pass) | SKIP (any fail) | UNKNOWN (no fail, some unknown)
	Checks           []CopyCheck `json:"checks"`
	SuggestedSizeUSD float64     `json:"suggestedSizeUsd,omitempty"` // bankroll x copy_fraction; 0 when bankroll unset
	Guidance         []string    `json:"guidance"`
}

// copyGuidance is the manual advice printed on every assessment: holding and
// the information-source question cannot be checked automatically.
var copyGuidance = []string{
	"Hold to resolution by default; exiting early is better only on your own signal, not the whale's.",
	"Ask: what is this wallet's information source? (manual check; do not copy without an answer)",
}

func chk(rule, status, format string, args ...any) CopyCheck {
	return CopyCheck{Rule: rule, Status: status, Detail: fmt.Sprintf(format, args...)}
}

// hasSignal reports whether a saved sharp met the named section C signal.
func hasSignal(e SharpEntry, name string) bool {
	for _, s := range e.Signals {
		if s == name {
			return true
		}
	}
	return false
}

// assessCopy applies the section D rules. entry is the wallet's saved sharp
// record (nil when the wallet is not in the sharps section, i.e. never
// evaluated or rejected); alert supplies the signal age, market liquidity and
// whether the wallet already holds the opposite outcome (nil = not known).
func assessCopy(cfg CopyConfig, entry *SharpEntry, alert WhaleTrade, now time.Time) CopyAssessment {
	var checks []CopyCheck

	// Sharp record: hedgers, lucky streaks (concentration) and the other
	// disqualifiers are already screened out by the sharp filter.
	switch {
	case entry == nil:
		checks = append(checks, chk("sharp_wallet", checkUnknown, "wallet has no saved sharp evaluation"))
	case entry.Status != sharpStatusSharp:
		checks = append(checks, chk("sharp_wallet", checkFail, "wallet is on the sharps list but failing its re-check"))
	default:
		checks = append(checks, chk("sharp_wallet", checkPass, "passed the sharp filter (score %d/5)", entry.Score))
	}

	// Niche specialist, not a volume leader.
	switch {
	case entry == nil:
		checks = append(checks, chk("niche_specialist", checkUnknown, "no sharp record"))
	case hasSignal(*entry, "niche"):
		checks = append(checks, chk("niche_specialist", checkPass, "specialist in %q", entry.Metrics.TopCategory))
	default:
		checks = append(checks, chk("niche_specialist", checkFail, "not a niche specialist"))
	}

	// Win rate >= MinWinRate over >= MinTrades entries in one category.
	switch {
	case entry == nil:
		checks = append(checks, chk("category_win_rate", checkUnknown, "no sharp record"))
	default:
		best := ""
		ok := false
		for _, c := range entry.Categories {
			if c.Entries >= cfg.MinTrades && c.WinRate >= cfg.MinWinRate {
				ok = true
				best = fmt.Sprintf("%.0f%% over %d entries in %q", c.WinRate*100, c.Entries, c.Tag)
				break
			}
		}
		if ok {
			checks = append(checks, chk("category_win_rate", checkPass, "%s", best))
		} else {
			checks = append(checks, chk("category_win_rate", checkFail,
				"no category with win rate >= %.0f%% over >= %d entries", cfg.MinWinRate*100, cfg.MinTrades))
		}
	}

	// Market liquidity floor.
	switch liq := alert.Market.Liquidity; {
	case liq <= 0:
		checks = append(checks, chk("market_liquidity", checkUnknown, "market liquidity not reported"))
	case liq >= cfg.MinLiquidity:
		checks = append(checks, chk("market_liquidity", checkPass, "$%.0f (>= $%.0f)", liq, cfg.MinLiquidity))
	default:
		checks = append(checks, chk("market_liquidity", checkFail, "$%.0f (< $%.0f)", liq, cfg.MinLiquidity))
	}

	// Skip early arb / hedging: the wallet holds the other side of this market.
	switch h := alert.Context.WalletHoldsOpposite; {
	case h == nil:
		checks = append(checks, chk("not_hedging", checkUnknown, "positions lookup unavailable"))
	case *h:
		checks = append(checks, chk("not_hedging", checkFail, "wallet also holds the opposite outcome (arb/hedge)"))
	default:
		checks = append(checks, chk("not_hedging", checkPass, "no opposite position in this market"))
	}

	// Skip signals older than MaxSignalAge.
	age := now.Sub(time.Unix(alert.Trade.Timestamp, 0))
	if age <= cfg.MaxSignalAge.Duration {
		checks = append(checks, chk("signal_age", checkPass, "%.0fs old (<= %.0fs)", age.Seconds(), cfg.MaxSignalAge.Seconds()))
	} else {
		checks = append(checks, chk("signal_age", checkFail, "%.0fs old (> %.0fs): too late to copy", age.Seconds(), cfg.MaxSignalAge.Seconds()))
	}

	verdict := copyVerdictCopy
	for _, c := range checks {
		if c.Status == checkFail {
			verdict = copyVerdictSkip
			break
		}
		if c.Status == checkUnknown {
			verdict = copyVerdictUnknown
		}
	}

	a := CopyAssessment{Verdict: verdict, Checks: checks, Guidance: copyGuidance}
	if cfg.BankrollUSD > 0 && cfg.CopyFraction > 0 {
		// Fixed share of the user's own bankroll, never the whale's size.
		a.SuggestedSizeUSD = cfg.BankrollUSD * cfg.CopyFraction
	}
	return a
}
