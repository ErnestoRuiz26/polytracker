package main

// backfill.go — `backfill` command. Joins every recorded whale alert with
// what happened next: the alerted outcome token's price at fixed horizons
// after the trade (1m, 5m, 1h, 24h) and, once the market settles, whether the
// whale was right. The result is the outcome table every model in
// docs/math-models-research.md trains or is validated on (event study,
// calibrated q-hat, wallet skill).
//
// Alerts come from the durable archive (alert_archive_file) plus any session
// logs still on disk; duplicates are merged by trade identity. The command is
// incremental: rows already settled with all horizons fetched are kept as-is,
// so re-running it only does work for alerts still in flight.
//
// Every feature column is the alert's own snapshot at alert time, so the
// table carries no lookahead: outcomes are the only post-alert columns.

import (
	"bufio"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// horizon is one post-alert checkpoint for the event study.
type horizon struct {
	Label string
	D     time.Duration
}

// backfillHorizons are the checkpoints measured after each alert. The short
// ones share one price-history window; 24h gets its own.
var backfillHorizons = []horizon{
	{"1m", time.Minute},
	{"5m", 5 * time.Minute},
	{"1h", time.Hour},
	{"24h", 24 * time.Hour},
}

const (
	// shortWindow covers the 1m/5m/1h horizons in one request; the API
	// returns ~1-minute samples for windows this size.
	shortWindow = 2 * time.Hour
	// dayWindowPad is the half-width around t+24h fetched for that horizon.
	dayWindowPad = time.Hour
)

// Row statuses.
const (
	bfStatusOpen    = "open"     // market not yet settled
	bfStatusWon     = "resolved" // settled; see Won
	bfStatusVoid    = "void"     // settled 50/50 (all outcomes equal)
	bfStatusUnknown = "unknown"  // market or outcome token not found
)

// BackfillRow is one alert joined with its outcomes. Pointer fields are nil
// (null in JSON, blank in CSV) until known.
type BackfillRow struct {
	Key string `json:"key"`

	// Identity.
	AlertTs     int64  `json:"alertTs"` // trade timestamp, epoch seconds
	Wallet      string `json:"wallet"`
	TxHash      string `json:"txHash"`
	ConditionID string `json:"conditionId"`
	TokenID     string `json:"tokenId,omitempty"`
	Question    string `json:"question"`
	MarketURL   string `json:"marketUrl"`
	Category    string `json:"category,omitempty"`
	Outcome     string `json:"outcome"`
	Side        string `json:"side"`

	// Features, as captured at alert time.
	EntryPrice     float64            `json:"entryPrice"`
	USDValue       float64            `json:"usdValue"`
	TradeToOI      float64            `json:"tradeToOi"`
	PriceRoom      float64            `json:"priceRoom"`
	DaysToRes      float64            `json:"daysToResolution"`
	MidAtAlert     float64            `json:"midAtAlert"`
	PositionAction string             `json:"positionAction"`
	SignalScore    float64            `json:"signalScore"`
	ScoreBreakdown map[string]float64 `json:"scoreBreakdown,omitempty"`
	WalletPnl      *float64           `json:"walletPnl"`
	WalletWinRate  *float64           `json:"walletWinRate"`
	WalletDecided  int                `json:"walletDecided"`
	CopyVerdict    string             `json:"copyVerdict,omitempty"`

	// Outcomes. Prices are the alerted outcome token's price at each horizon;
	// Drift is that move signed in the whale's direction (+ = whale was right
	// so far).
	Prices map[string]*float64 `json:"prices"`
	Drift  map[string]*float64 `json:"drift"`

	Status       string   `json:"status"`
	Settlement   *float64 `json:"settlement"`   // outcome token's settle price (1, 0, or 0.5 void)
	WhaleCorrect *bool    `json:"whaleCorrect"` // nil until resolved (and for void)
	ExcessReturn *float64 `json:"excessReturn"` // sign × (settlement − entry), per share
	CopyReturn1m *float64 `json:"copyReturn1m"` // same, entering at the 1m price instead

	// Fetch bookkeeping: a window is marked done only once it has fully
	// elapsed, so partial windows are retried on the next run.
	ShortDone bool   `json:"shortDone"`
	DayDone   bool   `json:"dayDone"`
	UpdatedAt string `json:"updatedAt"`
}

// direction is +1 when the whale bet on the outcome (BUY) and −1 when it bet
// against it (SELL of that outcome's shares).
func (r *BackfillRow) direction() float64 {
	if strings.EqualFold(r.Side, "SELL") {
		return -1
	}
	return 1
}

// complete reports whether nothing about the row can change any more.
func (r *BackfillRow) complete() bool {
	settled := r.Status == bfStatusWon || r.Status == bfStatusVoid || r.Status == bfStatusUnknown
	return settled && r.ShortDone && r.DayDone
}

// alertKey identifies one whale trade across archive and log copies.
func alertKey(a WhaleTrade) string {
	return strings.ToLower(a.Trade.Wallet) + "|" + a.Trade.TxHash + "|" +
		a.Trade.Outcome + "|" + strings.ToUpper(a.Trade.Side) + "|" +
		strconv.FormatInt(a.Trade.Timestamp, 10)
}

// newBackfillRow seeds a row from an alert's at-alert-time snapshot.
func newBackfillRow(a WhaleTrade) BackfillRow {
	c := a.Context
	r := BackfillRow{
		Key:            alertKey(a),
		AlertTs:        a.Trade.Timestamp,
		Wallet:         strings.ToLower(a.Trade.Wallet),
		TxHash:         a.Trade.TxHash,
		ConditionID:    a.Market.ConditionID,
		Question:       a.Market.Question,
		MarketURL:      a.Market.MarketURL,
		Outcome:        a.Trade.Outcome,
		Side:           strings.ToUpper(a.Trade.Side),
		EntryPrice:     a.Trade.Price,
		USDValue:       a.Trade.USDValue,
		TradeToOI:      c.TradeToOIRatio,
		PriceRoom:      c.PriceRoom,
		DaysToRes:      c.TimeToResolutionDays,
		MidAtAlert:     c.CurrentMidpoint,
		PositionAction: c.PositionAction,
		SignalScore:    c.SignalScore,
		ScoreBreakdown: c.ScoreBreakdown,
		Prices:         map[string]*float64{},
		Drift:          map[string]*float64{},
		Status:         bfStatusOpen,
	}
	if ws := c.WalletStats; ws != nil {
		r.WalletPnl = ptr(ws.TotalPnl)
		r.WalletWinRate = ptr(ws.WinRate)
		r.WalletDecided = ws.Decided
	}
	if c.Copy != nil {
		r.CopyVerdict = c.Copy.Verdict
	}
	return r
}

func ptr[T any](v T) *T { return &v }

// ---------------------------------------------------------------------------
// Loading alerts
// ---------------------------------------------------------------------------

// loadAlerts reads every alert from the JSONL archive and from session logs
// in logDir, de-duplicated by alertKey. Missing sources are skipped. Returned
// oldest first.
func loadAlerts(archivePath, logDir string) ([]WhaleTrade, error) {
	byKey := map[string]WhaleTrade{}
	add := func(a WhaleTrade) {
		if a.Trade.Timestamp == 0 || a.Market.ConditionID == "" {
			return
		}
		byKey[alertKey(a)] = a
	}

	if archivePath != "" {
		if err := scanJSONLines(archivePath, func(line []byte) {
			var a WhaleTrade
			if json.Unmarshal(line, &a) == nil {
				add(a)
			}
		}); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("read alert archive: %w", err)
		}
	}

	if logDir != "" {
		logs, _ := filepath.Glob(filepath.Join(logDir, "session_*.log"))
		for _, path := range logs {
			_ = scanJSONLines(path, func(line []byte) {
				var rec struct {
					Msg       string          `json:"msg"`
					FullAlert json.RawMessage `json:"full_alert"`
				}
				if json.Unmarshal(line, &rec) != nil || rec.Msg != "WHALE_TRADE_DETECTED" {
					return
				}
				var a WhaleTrade
				if json.Unmarshal(rec.FullAlert, &a) == nil {
					add(a)
				}
			})
		}
	}

	out := make([]WhaleTrade, 0, len(byKey))
	for _, a := range byKey {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Trade.Timestamp < out[j].Trade.Timestamp })
	return out, nil
}

// scanJSONLines calls fn for each non-empty line of path. Lines can be long
// (full alert payloads), so the scanner buffer is raised.
func scanJSONLines(path string, fn func([]byte)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		if line := sc.Bytes(); len(line) > 0 {
			fn(line)
		}
	}
	return sc.Err()
}

// ---------------------------------------------------------------------------
// Persisted table
// ---------------------------------------------------------------------------

// BackfillTable is the on-disk shape of backfill.json.
type BackfillTable struct {
	GeneratedAt string        `json:"generatedAt"`
	Rows        []BackfillRow `json:"rows"`
}

// loadBackfillTable reads an existing table; a missing file is an empty table.
func loadBackfillTable(path string) (BackfillTable, error) {
	var t BackfillTable
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return t, nil
	}
	if err != nil {
		return t, err
	}
	if err := json.Unmarshal(data, &t); err != nil {
		return t, fmt.Errorf("parse %s: %w", path, err)
	}
	return t, nil
}

// saveBackfillTable writes the JSON table and its CSV twin (same path with a
// .csv extension) atomically via temp-file rename.
func saveBackfillTable(path string, t BackfillTable) error {
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(path, append(data, '\n')); err != nil {
		return err
	}
	csvPath := strings.TrimSuffix(path, filepath.Ext(path)) + ".csv"
	var b strings.Builder
	if err := writeBackfillCSV(&b, t.Rows); err != nil {
		return err
	}
	return writeFileAtomic(csvPath, []byte(b.String()))
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// writeBackfillCSV writes one flat row per alert for spreadsheets/pandas.
func writeBackfillCSV(w interface{ WriteString(string) (int, error) }, rows []BackfillRow) error {
	cw := csv.NewWriter(stringWriter{w})
	header := []string{
		"alert_time", "wallet", "condition_id", "question", "category", "outcome", "side",
		"entry_price", "usd_value", "trade_to_oi", "price_room", "days_to_resolution",
		"mid_at_alert", "position_action", "signal_score",
		"wallet_pnl", "wallet_win_rate", "wallet_decided", "copy_verdict",
	}
	for _, h := range backfillHorizons {
		header = append(header, "price_"+h.Label)
	}
	for _, h := range backfillHorizons {
		header = append(header, "drift_"+h.Label)
	}
	header = append(header, "status", "settlement", "whale_correct", "excess_return", "copy_return_1m", "market_url", "tx_hash")
	if err := cw.Write(header); err != nil {
		return err
	}
	for _, r := range rows {
		rec := []string{
			time.Unix(r.AlertTs, 0).UTC().Format(time.RFC3339), r.Wallet, r.ConditionID, r.Question,
			r.Category, r.Outcome, r.Side,
			fnum(r.EntryPrice), fnum(r.USDValue), fnum(r.TradeToOI), fnum(r.PriceRoom), fnum(r.DaysToRes),
			fnum(r.MidAtAlert), r.PositionAction, fnum(r.SignalScore),
			fptr(r.WalletPnl), fptr(r.WalletWinRate), strconv.Itoa(r.WalletDecided), r.CopyVerdict,
		}
		for _, h := range backfillHorizons {
			rec = append(rec, fptr(r.Prices[h.Label]))
		}
		for _, h := range backfillHorizons {
			rec = append(rec, fptr(r.Drift[h.Label]))
		}
		correct := ""
		if r.WhaleCorrect != nil {
			correct = strconv.FormatBool(*r.WhaleCorrect)
		}
		rec = append(rec, r.Status, fptr(r.Settlement), correct, fptr(r.ExcessReturn), fptr(r.CopyReturn1m), r.MarketURL, r.TxHash)
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

type stringWriter struct {
	w interface{ WriteString(string) (int, error) }
}

func (s stringWriter) Write(p []byte) (int, error) { return s.w.WriteString(string(p)) }

func fnum(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func fptr(v *float64) string {
	if v == nil {
		return ""
	}
	return fnum(*v)
}

// ---------------------------------------------------------------------------
// Outcome computation (pure)
// ---------------------------------------------------------------------------

// priceAfter returns the latest sample in pts with floor ≤ timestamp ≤
// target: the price as of target, measured strictly after the trade.
func priceAfter(pts []PricePoint, floor, target int64) (float64, bool) {
	best, found := PricePoint{}, false
	for _, p := range pts {
		if p.Timestamp < floor || p.Timestamp > target {
			continue
		}
		if !found || p.Timestamp > best.Timestamp {
			best, found = p, true
		}
	}
	return best.Price, found
}

// applyPrices fills the horizons in hs from pts. floorFor gives the earliest
// acceptable sample time for each target.
func (r *BackfillRow) applyPrices(pts []PricePoint, hs []horizon, floorFor func(target int64) int64) {
	for _, h := range hs {
		target := r.AlertTs + int64(h.D/time.Second)
		if p, ok := priceAfter(pts, floorFor(target), target); ok {
			r.Prices[h.Label] = ptr(p)
			r.Drift[h.Label] = ptr(round6(r.direction() * (p - r.EntryPrice)))
		}
	}
}

// applySettlement sets status and resolution outcomes from a Gamma market.
func (r *BackfillRow) applySettlement(m GammaMarket) {
	if r.Category == "" {
		r.Category = primaryCategory(m.Tags)
	}
	if r.TokenID == "" {
		tok, ok := m.TokenForOutcome(r.Outcome)
		if !ok {
			r.Status = bfStatusUnknown
			return
		}
		r.TokenID = tok
	}
	if !m.Resolved() {
		r.Status = bfStatusOpen
		return
	}
	prices, ok := m.TokenOutcomes()
	if !ok {
		r.Status = bfStatusOpen
		return
	}
	settle, ok := prices[r.TokenID]
	if !ok {
		r.Status = bfStatusUnknown
		return
	}
	r.Settlement = ptr(settle)
	r.ExcessReturn = ptr(round6(r.direction() * (settle - r.EntryPrice)))
	if p1 := r.Prices["1m"]; p1 != nil {
		r.CopyReturn1m = ptr(round6(r.direction() * (settle - *p1)))
	}
	if settle != 0 && settle != 1 {
		r.Status = bfStatusVoid
		r.WhaleCorrect = nil
		return
	}
	r.Status = bfStatusWon
	r.WhaleCorrect = ptr((settle == 1) == (r.direction() > 0))
}

// broadCategories are Polymarket's top-level sections (and fee categories),
// by tag slug. A market carries many tags; grouping wants exactly one.
var broadCategories = []string{
	"politics", "sports", "crypto", "finance", "economy", "business", "tech",
	"science", "culture", "pop-culture", "geopolitics", "world", "weather", "elections",
}

// primaryCategory picks a market's broad category: the first tag (in
// broadCategories priority order) present, else the first tag's label.
func primaryCategory(tags []GammaTag) string {
	have := make(map[string]string, len(tags))
	for _, t := range tags {
		slug := strings.ToLower(t.Slug)
		if slug == "" {
			slug = strings.ToLower(strings.ReplaceAll(t.Label, " ", "-"))
		}
		have[slug] = t.Label
	}
	for _, c := range broadCategories {
		if label, ok := have[c]; ok {
			return label
		}
	}
	if len(tags) > 0 {
		return tags[0].Label
	}
	return ""
}

func round6(v float64) float64 { return math.Round(v*1e6) / 1e6 }

// ---------------------------------------------------------------------------
// Summary (event study)
// ---------------------------------------------------------------------------

// HorizonStat is the event-study result at one horizon.
type HorizonStat struct {
	Horizon   string  `json:"horizon"`
	N         int     `json:"n"`
	MeanDrift float64 `json:"meanDrift"`
	StdErr    float64 `json:"stdErr"`
	PctUp     float64 `json:"pctPositive"` // share of alerts with drift > 0
}

// ScoreBucketStat is resolved performance within a signal-score band.
type ScoreBucketStat struct {
	Label        string  `json:"label"`
	N            int     `json:"n"`
	Accuracy     float64 `json:"accuracy"`
	MeanExcess   float64 `json:"meanExcessReturn"`
	MeanCopy1m   float64 `json:"meanCopyReturn1m"`
	NCopy1m      int     `json:"nCopy1m"`
	MeanEntryPx  float64 `json:"meanEntryPrice"`
	StdErrExcess float64 `json:"stdErrExcess"`
}

// BackfillSummary aggregates a table for the CLI report and dashboard.
type BackfillSummary struct {
	Total      int               `json:"total"`
	Open       int               `json:"open"`
	Resolved   int               `json:"resolved"`
	Void       int               `json:"void"`
	Unknown    int               `json:"unknown"`
	Horizons   []HorizonStat     `json:"horizons"`
	Overall    ScoreBucketStat   `json:"overall"`
	ByScore    []ScoreBucketStat `json:"byScore"`
	ByCategory []ScoreBucketStat `json:"byCategory"`
}

// summarizeBackfill computes the event study and resolved-outcome stats.
func summarizeBackfill(rows []BackfillRow) BackfillSummary {
	s := BackfillSummary{Total: len(rows)}
	for _, r := range rows {
		switch r.Status {
		case bfStatusOpen:
			s.Open++
		case bfStatusWon:
			s.Resolved++
		case bfStatusVoid:
			s.Void++
		default:
			s.Unknown++
		}
	}

	for _, h := range backfillHorizons {
		var xs []float64
		up := 0
		for _, r := range rows {
			if d := r.Drift[h.Label]; d != nil {
				xs = append(xs, *d)
				if *d > 0 {
					up++
				}
			}
		}
		st := HorizonStat{Horizon: h.Label, N: len(xs)}
		if len(xs) > 0 {
			st.MeanDrift, st.StdErr = meanSE(xs)
			st.PctUp = float64(up) / float64(len(xs))
		}
		s.Horizons = append(s.Horizons, st)
	}

	resolved := make([]BackfillRow, 0, s.Resolved)
	for _, r := range rows {
		if r.Status == bfStatusWon {
			resolved = append(resolved, r)
		}
	}
	s.Overall = bucketStat("all", resolved)

	bands := []struct {
		label  string
		lo, hi float64
	}{{"0-40", 0, 40}, {"40-60", 40, 60}, {"60-80", 60, 80}, {"80-100", 80, 101}}
	for _, b := range bands {
		var in []BackfillRow
		for _, r := range resolved {
			if r.SignalScore >= b.lo && r.SignalScore < b.hi {
				in = append(in, r)
			}
		}
		s.ByScore = append(s.ByScore, bucketStat(b.label, in))
	}

	byCat := map[string][]BackfillRow{}
	for _, r := range resolved {
		c := r.Category
		if c == "" {
			c = "(none)"
		}
		byCat[c] = append(byCat[c], r)
	}
	for c, in := range byCat {
		s.ByCategory = append(s.ByCategory, bucketStat(c, in))
	}
	sort.Slice(s.ByCategory, func(i, j int) bool { return s.ByCategory[i].N > s.ByCategory[j].N })
	return s
}

func bucketStat(label string, rows []BackfillRow) ScoreBucketStat {
	st := ScoreBucketStat{Label: label, N: len(rows)}
	if len(rows) == 0 {
		return st
	}
	var ex, cp []float64
	correct := 0
	var px float64
	for _, r := range rows {
		if r.WhaleCorrect != nil && *r.WhaleCorrect {
			correct++
		}
		if r.ExcessReturn != nil {
			ex = append(ex, *r.ExcessReturn)
		}
		if r.CopyReturn1m != nil {
			cp = append(cp, *r.CopyReturn1m)
		}
		px += r.EntryPrice
	}
	st.Accuracy = float64(correct) / float64(len(rows))
	st.MeanEntryPx = px / float64(len(rows))
	if len(ex) > 0 {
		st.MeanExcess, st.StdErrExcess = meanSE(ex)
	}
	if len(cp) > 0 {
		st.MeanCopy1m, _ = meanSE(cp)
		st.NCopy1m = len(cp)
	}
	return st
}

// meanSE returns the sample mean and its standard error (0 for n < 2).
func meanSE(xs []float64) (mean, se float64) {
	n := float64(len(xs))
	for _, x := range xs {
		mean += x
	}
	mean /= n
	if len(xs) < 2 {
		return mean, 0
	}
	var ss float64
	for _, x := range xs {
		ss += (x - mean) * (x - mean)
	}
	return mean, math.Sqrt(ss/(n-1)) / math.Sqrt(n)
}

// ---------------------------------------------------------------------------
// Orchestration
// ---------------------------------------------------------------------------

// BackfillOptions control one backfill run.
type BackfillOptions struct {
	ArchivePath string
	LogDir      string
	OutPath     string
	Now         func() time.Time // injectable for tests
}

// updateBackfill loads alerts, merges them with the existing table, fetches
// whatever outcomes are now knowable, and saves. Returns the new table.
func updateBackfill(ctx context.Context, client *Client, opt BackfillOptions) (BackfillTable, error) {
	now := time.Now
	if opt.Now != nil {
		now = opt.Now
	}

	alerts, err := loadAlerts(opt.ArchivePath, opt.LogDir)
	if err != nil {
		return BackfillTable{}, err
	}
	prev, err := loadBackfillTable(opt.OutPath)
	if err != nil {
		return BackfillTable{}, err
	}

	rows := make(map[string]*BackfillRow, len(prev.Rows)+len(alerts))
	for i := range prev.Rows {
		r := prev.Rows[i]
		if r.Prices == nil {
			r.Prices = map[string]*float64{}
		}
		if r.Drift == nil {
			r.Drift = map[string]*float64{}
		}
		rows[r.Key] = &r
	}
	for _, a := range alerts {
		k := alertKey(a)
		if _, ok := rows[k]; !ok {
			r := newBackfillRow(a)
			rows[k] = &r
		}
	}

	// Settlement for every condition still in flight, in one batched pass.
	var pending []*BackfillRow
	condSet := map[string]struct{}{}
	for _, r := range rows {
		if r.complete() {
			continue
		}
		pending = append(pending, r)
		condSet[r.ConditionID] = struct{}{}
	}
	conds := make([]string, 0, len(condSet))
	for c := range condSet {
		conds = append(conds, c)
	}
	markets := map[string]GammaMarket{}
	if len(conds) > 0 {
		markets, err = client.FetchGammaMarkets(ctx, conds)
		if err != nil {
			slog.Warn("market lookup incomplete; affected rows stay open", "error", err)
		}
	}

	nowTs := now().Unix()
	stamp := now().UTC().Format(time.RFC3339)
	for _, r := range pending {
		if ctx.Err() != nil {
			break
		}
		if m, ok := markets[r.ConditionID]; ok {
			r.applySettlement(m)
		} else if err == nil {
			// Lookup succeeded but Gamma doesn't know the market.
			r.Status = bfStatusUnknown
		}
		if r.TokenID != "" {
			fetchHorizonPrices(ctx, client, r, nowTs)
			// 1m price may have just arrived after settlement was applied.
			if r.CopyReturn1m == nil && r.Settlement != nil {
				if m, ok := markets[r.ConditionID]; ok {
					r.applySettlement(m)
				}
			}
		} else if r.Status == bfStatusUnknown {
			r.ShortDone, r.DayDone = true, true // nothing to fetch
		}
		r.UpdatedAt = stamp
	}

	out := BackfillTable{GeneratedAt: stamp, Rows: make([]BackfillRow, 0, len(rows))}
	for _, r := range rows {
		out.Rows = append(out.Rows, *r)
	}
	sort.Slice(out.Rows, func(i, j int) bool { return out.Rows[i].AlertTs > out.Rows[j].AlertTs })
	if err := saveBackfillTable(opt.OutPath, out); err != nil {
		return out, fmt.Errorf("save backfill: %w", err)
	}
	return out, nil
}

// fetchHorizonPrices fills whichever horizons have elapsed and are missing.
// Failures are logged and retried on the next run.
func fetchHorizonPrices(ctx context.Context, client *Client, r *BackfillRow, nowTs int64) {
	t := r.AlertTs
	short := backfillHorizons[:3]
	day := backfillHorizons[3:]

	if !r.ShortDone && nowTs >= t+int64(time.Minute/time.Second) {
		end := min(t+int64(shortWindow/time.Second), nowTs)
		pts, err := client.FetchPriceHistory(ctx, r.TokenID, t, end)
		if err != nil {
			slog.Debug("short-horizon price fetch failed", "key", r.Key, "error", err)
		} else {
			// A horizon's sample must be at least halfway there, so a coarse
			// series can't pass a 31-minute price off as the 1h price.
			r.applyPrices(pts, short, func(target int64) int64 { return t + (target-t)/2 })
			if nowTs >= t+int64(shortWindow/time.Second) {
				r.ShortDone = true
			}
		}
	}

	dayTarget := t + int64(24*time.Hour/time.Second)
	pad := int64(dayWindowPad / time.Second)
	if !r.DayDone && nowTs >= dayTarget {
		end := min(dayTarget+pad, nowTs)
		pts, err := client.FetchPriceHistory(ctx, r.TokenID, dayTarget-pad, end)
		if err != nil {
			slog.Debug("24h price fetch failed", "key", r.Key, "error", err)
		} else {
			r.applyPrices(pts, day, func(target int64) int64 { return target - pad })
			if nowTs >= dayTarget+pad {
				r.DayDone = true
			}
		}
	}
}

// RunBackfill is the CLI entry: update the table and print the event study.
func RunBackfill(ctx context.Context, client *Client, cfg *Config) error {
	sp := startSpinner("Backfilling alert outcomes")
	t, err := updateBackfill(ctx, client, BackfillOptions{
		ArchivePath: cfg.AlertArchiveFile,
		LogDir:      "logs",
		OutPath:     cfg.BackfillFile,
	})
	if err != nil {
		sp.Stop("Backfill failed")
		return err
	}
	sp.Stop(fmt.Sprintf("Backfilled %d alerts", len(t.Rows)))
	printBackfillSummary(summarizeBackfill(t.Rows), cfg.BackfillFile)
	return nil
}

func printBackfillSummary(s BackfillSummary, path string) {
	fmt.Printf("Backfill table: %s (+ .csv)\n", path)
	fmt.Printf("Alerts: %d total — %d resolved, %d open, %d void, %d unknown\n\n",
		s.Total, s.Resolved, s.Open, s.Void, s.Unknown)
	if s.Total == 0 {
		fmt.Println("No alerts recorded yet. Run `./polytracker track` to collect some; they are archived automatically.")
		return
	}

	fmt.Println("Event study — price drift after alert, signed in whale's direction:")
	fmt.Printf("  %-8s %6s %10s %9s %8s\n", "horizon", "n", "mean", "± se", "% up")
	for _, h := range s.Horizons {
		if h.N == 0 {
			fmt.Printf("  %-8s %6d %10s\n", h.Horizon, 0, "—")
			continue
		}
		fmt.Printf("  %-8s %6d %+10.4f %9.4f %7.0f%%\n", h.Horizon, h.N, h.MeanDrift, h.StdErr, h.PctUp*100)
	}

	fmt.Println("\nResolved outcomes by signal score:")
	fmt.Printf("  %-8s %6s %9s %11s %9s %12s\n", "score", "n", "accuracy", "excess/sh", "± se", "copy@1m/sh")
	for _, b := range append(s.ByScore, s.Overall) {
		if b.N == 0 {
			fmt.Printf("  %-8s %6d %9s\n", b.Label, 0, "—")
			continue
		}
		copy1m := "—"
		if b.NCopy1m > 0 {
			copy1m = fmt.Sprintf("%+.4f", b.MeanCopy1m)
		}
		fmt.Printf("  %-8s %6d %8.0f%% %+11.4f %9.4f %12s\n", b.Label, b.N, b.Accuracy*100, b.MeanExcess, b.StdErrExcess, copy1m)
	}
	fmt.Println("\nexcess/sh = settlement − entry per share in the whale's direction (fees not included).")
	fmt.Println("Small n means noise: treat results under ~100 resolved alerts as anecdotes.")
}
