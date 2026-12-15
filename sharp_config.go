package main

// sharp_config.go — every threshold of the sharp-wallet filter (sections A-C)
// and the copy rules (section D). Defaults are the values from the filter spec;
// override any of them under "sharp" / "copy" in settings.json.

import "time"

// SharpConfig holds the thresholds for qualifying a wallet as a "sharp".
type SharpConfig struct {
	// Enabled turns sharp evaluation on. It runs inside auto-scout, so
	// auto_scout must also be on.
	Enabled bool `json:"enabled"`

	// MinPositions is the cheap prefilter: a wallet whose already-fetched
	// track record has fewer positions, or non-positive blended P&L, is not
	// worth the full (rate-limited) sharp evaluation.
	MinPositions int `json:"min_positions"`

	// --- A. Required: all must pass ---
	MinResolved        int     `json:"min_resolved"`         // resolved entries >=
	MinEdge            float64 `json:"min_edge"`             // mean(outcome - price) >
	MaxPValue          float64 `json:"max_p_value"`          // one-sided z-test p <
	MinROI             float64 `json:"min_roi"`              // ROI >
	MaxDrawdown        float64 `json:"max_drawdown"`         // max drawdown <=
	CategoryMinMarkets int     `json:"category_min_markets"` // markets in one category >=
	CategoryMinAtRisk  float64 `json:"category_min_at_risk"` // USD at risk in that category >=
	// MaxEntryPrice: entries priced at or above this do not count toward the
	// record (they are excluded, not disqualifying).
	MaxEntryPrice float64 `json:"max_entry_price"`
	// IgnoredTags are Gamma tags too generic to count as a category.
	IgnoredTags []string `json:"ignored_tags"`

	// --- B. Disqualifiers: any one rejects ---
	MMTradesPerBet      float64  `json:"mm_trades_per_bet"`      // market maker: fills per market >
	MMRestingShare      float64  `json:"mm_resting_share"`       // market maker: resting-fill share >=
	MMBothSidesMarkets  int      `json:"mm_both_sides_markets"`  // markets with both sides filled that count as "both sides" (spec gives no threshold)
	MMFillsPerDay       float64  `json:"mm_fills_per_day"`       // market maker: fills/active day >=
	BotFillsPerDay      float64  `json:"bot_fills_per_day"`      // bot: fills/active day >
	BotShortCryptoShare float64  `json:"bot_short_crypto_share"` // bot: share in 5/15-minute crypto markets >=
	HedgerShare         float64  `json:"hedger_share"`           // hedger: markets with both outcomes bought >=
	SniperShare         float64  `json:"sniper_share"`           // sniper: entries near close >
	SniperWindowMinutes int      `json:"sniper_window_minutes"`  // "near close" window
	ConcentrationShare  float64  `json:"concentration_share"`    // one trade/market share of profit >=
	InactiveDays        int      `json:"inactive_days"`          // no trade for this many days
	TradeLookbackDays   int      `json:"trade_lookback_days"`    // window for fills-based rules
	MaxTradeRows        int      `json:"max_trade_rows"`         // per taker_only variant
	MaxRebateRows       int      `json:"max_rebate_rows"`        // activity rows to sum
	ProfitWindowDays    int      `json:"profit_window_days"`     // "recent profit" window
	RecheckInterval     Duration `json:"recheck_interval"`       // re-evaluate saved sharps this often

	// --- C. Supporting signals (score 0-5, never blocks a save) ---
	CLVSampleSize        int      `json:"clv_sample_size"`         // entries priced against the closing line
	CLVCutoffBeforeClose Duration `json:"clv_cutoff_before_close"` // closing line = price this long before close
	LimitOrderShare      float64  `json:"limit_order_share"`       // resting-fill share >= counts as "uses limit orders"
	NicheShare           float64  `json:"niche_share"`             // top category share of counted markets >=
	GenericTags          []string `json:"generic_tags"`            // categories too broad to be a niche
	ContestedLo          float64  `json:"contested_lo"`
	ContestedHi          float64  `json:"contested_hi"`
	ContestedShare       float64  `json:"contested_share"`  // share of entries priced in [lo, hi] >=
	WeeklyWinShare       float64  `json:"weekly_win_share"` // share of active weeks profitable >
	MinWeeks             int      `json:"min_weeks"`        // active weeks needed to judge
}

// CopyConfig holds the section D rules applied to whale alerts.
type CopyConfig struct {
	// Gate drops alerts whose copy verdict is not COPY. Off by default: alerts
	// are only annotated, never silently dropped.
	Gate bool `json:"gate"`

	BankrollUSD  float64  `json:"bankroll_usd"`  // the user's own bankroll; 0 = unset
	CopyFraction float64  `json:"copy_fraction"` // fixed share of bankroll per copy
	MinWinRate   float64  `json:"min_win_rate"`  // in one category...
	MinTrades    int      `json:"min_trades"`    // ...over at least this many entries
	MinLiquidity float64  `json:"min_liquidity"` // market liquidity floor (USD)
	MaxSignalAge Duration `json:"max_signal_age"`
}

func defaultSharpConfig() SharpConfig {
	return SharpConfig{
		Enabled:      true,
		MinPositions: 30,

		MinResolved:        30,
		MinEdge:            0,
		MaxPValue:          0.01,
		MinROI:             0.05,
		MaxDrawdown:        0.25,
		CategoryMinMarkets: 20,
		CategoryMinAtRisk:  500,
		MaxEntryPrice:      0.90,
		IgnoredTags: []string{"recurring", "hide from new", "all", "featured", "new",
			"trending", "parent for derivative", "rewards 500", "rewards 200"},

		MMTradesPerBet:      10,
		MMRestingShare:      0.5,
		MMBothSidesMarkets:  1,
		MMFillsPerDay:       100,
		BotFillsPerDay:      200,
		BotShortCryptoShare: 0.5,
		HedgerShare:         0.5,
		SniperShare:         0.5,
		SniperWindowMinutes: 60,
		ConcentrationShare:  0.5,
		InactiveDays:        14,
		TradeLookbackDays:   30,
		MaxTradeRows:        3000,
		MaxRebateRows:       2000,
		ProfitWindowDays:    90,
		RecheckInterval:     Duration{24 * time.Hour},

		CLVSampleSize:        20,
		CLVCutoffBeforeClose: Duration{time.Hour},
		LimitOrderShare:      0.25,
		NicheShare:           0.6,
		GenericTags:          []string{"crypto", "politics", "sports", "world", "business", "culture"},
		ContestedLo:          0.20,
		ContestedHi:          0.80,
		ContestedShare:       0.6,
		WeeklyWinShare:       0.5,
		MinWeeks:             4,
	}
}

func defaultCopyConfig() CopyConfig {
	return CopyConfig{
		Gate:         false,
		BankrollUSD:  0,
		CopyFraction: 0.02,
		MinWinRate:   0.60,
		MinTrades:    100,
		MinLiquidity: 50000,
		MaxSignalAge: Duration{45 * time.Second},
	}
}
