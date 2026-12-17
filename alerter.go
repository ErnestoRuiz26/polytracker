package main

// alerter.go — Structured JSON alert output via slog.
// Each whale trade is emitted as a single JSON line to stdout,
// making it easy to pipe into log aggregators (Datadog, ELK, etc.).

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Alerter handles formatting and emitting whale trade alerts.
type Alerter struct {
	logger   *slog.Logger
	notifier *DiscordNotifier // nil when Discord notifications are off

	archiveMu sync.Mutex
	archive   io.Writer // append-only JSONL of alerts; nil when off
}

// OpenAlertArchive opens (creating dirs as needed) the append-only alert
// archive at path. Session logs are pruned daily; this file is the durable
// record the backfill command reads.
func OpenAlertArchive(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, fmt.Errorf("create archive dir: %w", err)
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
}

// SetArchive makes EmitAlert also append each alert as one JSON line to w.
func (a *Alerter) SetArchive(w io.Writer) {
	a.archiveMu.Lock()
	a.archive = w
	a.archiveMu.Unlock()
}

// archiveAlert appends one alert line to the archive (no-op when off).
func (a *Alerter) archiveAlert(alert WhaleTrade) {
	a.archiveMu.Lock()
	defer a.archiveMu.Unlock()
	if a.archive == nil {
		return
	}
	raw, err := json.Marshal(alert)
	if err != nil {
		return
	}
	if _, err := a.archive.Write(append(raw, '\n')); err != nil {
		slog.Warn("alert archive write failed", "error", err)
	}
}

// NewAlerter creates an Alerter that writes JSON to the provided writer and,
// when notifier is non-nil, pushes each alert to Discord.
func NewAlerter(w io.Writer, notifier *DiscordNotifier) *Alerter {
	return &Alerter{
		logger: slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
			// Alerts are always at INFO level — never suppressed.
			Level: slog.LevelInfo,
		})),
		notifier: notifier,
	}
}

// EmitAlert records a whale trade: the full structured JSON goes to the
// session log file, a human-readable summary is printed to stdout, and the
// alert is queued for Discord (no-op when notifications are off).
func (a *Alerter) EmitAlert(alert WhaleTrade) {
	a.logJSON(alert)
	a.archiveAlert(alert)
	printSummary(alert)
	a.notifier.Notify(alert)
}

// logJSON writes the full alert struct as a single JSON line to the log file.
func (a *Alerter) logJSON(alert WhaleTrade) {
	// Marshal the full alert struct so it nests cleanly in the slog output.
	raw, err := json.Marshal(alert)
	if err != nil {
		slog.Error("failed to marshal alert", "error", err)
		return
	}

	// Using RawMessage avoids double-encoding the nested payload.
	a.logger.Info("WHALE_TRADE_DETECTED",
		"market", alert.Market.Question,
		"usd_value", alert.Trade.USDValue,
		"oi_ratio_pct", alert.Context.TradeToOIRatio*100,
		"wallet", alert.Trade.Wallet,
		"full_alert", json.RawMessage(raw),
	)
}

// printSummary prints a readable, plain-English summary of an alert to stdout.
func printSummary(alert WhaleTrade) {
	placedTime := time.Unix(alert.Trade.Timestamp, 0).UTC().Format("2006-01-02 15:04:05 MST")
	fmt.Printf("__________________________________________________\n")
	fmt.Printf("USD Value of position: $%.2f\n", alert.Trade.USDValue)
	fmt.Printf("Market Name:           %s\n", alert.Market.Question)
	fmt.Printf("Placed At:             %s\n", placedTime)
	fmt.Printf("Wallet:                %s\n", alert.Trade.Wallet)
	fmt.Printf("Side:                  %s\n", alert.Trade.Side)
	if alert.Context.PositionAction != "" && alert.Context.PositionAction != actionUnknown {
		fmt.Printf("Position action:       %s (avg entry %.3f, realized P&L $%.2f)\n",
			alert.Context.PositionAction, alert.Context.WalletAvgPrice, alert.Context.WalletRealizedPnl)
	}
	if ws := alert.Context.WalletStats; ws != nil && ws.Decided > 0 {
		fmt.Printf("Whale track record:    $%+.2f P&L, %.0f%% win rate (%d/%d decided positions)\n",
			ws.TotalPnl, ws.WinRate*100, ws.Decided, ws.Positions)
	}
	fmt.Printf("Predicted outcome:     %s\n", alert.Trade.Outcome)
	fmt.Printf("Entry price:           %.3f  (room to 1.0: %.3f)\n", alert.Trade.Price, alert.Context.PriceRoom)
	if pct, ok := profitIfCorrect(alert.Trade.Price); ok {
		fmt.Printf("Profit if correct:     +%.0f%%\n", pct)
	}
	if mid := alert.Context.CurrentMidpoint; mid > 0 {
		fmt.Printf("Current midpoint:      %.3f  (drift since whale entry: %+.3f)\n",
			mid, mid-alert.Trade.Price)
	}
	if alert.Context.TimeToResolutionDays != 0 {
		fmt.Printf("Resolves in:           %.1f days\n", alert.Context.TimeToResolutionDays)
	}
	printCopyAssessment(alert.Context.Copy)
	b := alert.Context.ScoreBreakdown
	fmt.Printf("Signal score:          %.0f/100 (size %.2f room %.2f time %.2f action %.2f)\n",
		alert.Context.SignalScore, b["size"], b["room"], b["time"], b["action"])
	fmt.Printf("Market Link:           %s\n", alert.Market.MarketURL)
	fmt.Printf("__________________________________________________\n\n")
}

// profitIfCorrect returns the percentage return on stake if the bet resolves
// in the whale's favor (shares pay out 1.0 each). ok is false for degenerate
// prices where the number is meaningless.
func profitIfCorrect(price float64) (pct float64, ok bool) {
	if price <= 0 || price >= 1 {
		return 0, false
	}
	return (1 - price) / price * 100, true
}

// EmitSummary logs a cycle summary — useful for health monitoring.
func (a *Alerter) EmitSummary(marketsChecked, alertsEmitted int) {
	a.logger.Info("poll_cycle_complete",
		"markets_checked", marketsChecked,
		"alerts_emitted", alertsEmitted,
	)
}

// printCopyAssessment prints the section D copy rules for an alert.
func printCopyAssessment(c *CopyAssessment) {
	if c == nil {
		return
	}
	fmt.Printf("Copy verdict:          %s\n", c.Verdict)
	for _, ch := range c.Checks {
		fmt.Printf("  [%-7s] %-18s %s\n", ch.Status, ch.Rule, ch.Detail)
	}
	if c.SuggestedSizeUSD > 0 {
		fmt.Printf("  Suggested size:      $%.2f (fixed share of your bankroll, not the whale's size)\n", c.SuggestedSizeUSD)
	} else {
		fmt.Printf("  Suggested size:      set copy.bankroll_usd to size by your own bankroll, not the whale's\n")
	}
	for _, g := range c.Guidance {
		fmt.Printf("  * %s\n", g)
	}
}
