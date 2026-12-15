package main

// scout.go — Auto-scout mode. Every whale wallet that trips an alert in market
// mode is evaluated in the background through the same resolved-history
// pipeline as the `compare` command, and wallets earning a WATCH verdict are
// persisted to a local watchlist file. The tracker finds copy-worthy whales by
// itself; the user reviews watchlist.json and picks whom to follow live with
// `track --wallet=…`.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"
)

// WatchlistEntry is one scouted wallet in the watchlist file.
type WatchlistEntry struct {
	Wallet      string  `json:"wallet"`
	Verdict     string  `json:"verdict"`
	RealizedPnl float64 `json:"realizedPnl"`
	WinRate     float64 `json:"winRate"` // 0-1 over resolved positions
	ROI         float64 `json:"roi"`     // 0 when invested unknown
	Resolved    int     `json:"resolvedPositions"`
	TriggeredBy string  `json:"triggeredBy"` // market question of the alert that first surfaced the wallet
	AddedAt     string  `json:"addedAt"`
	UpdatedAt   string  `json:"updatedAt"`
}

// SharpEntry is one wallet in the watchlist's "sharps" section: a wallet that
// passed every required rule (A) and tripped no disqualifier (B) of the sharp
// filter. Status is "sharp" while it still qualifies and "failing" once a
// re-check fails; failing entries are kept (never auto-deleted) with the
// reasons in FailedRules so the user decides.
type SharpEntry struct {
	Wallet      string         `json:"wallet"`
	Status      string         `json:"status"` // sharpStatusSharp | sharpStatusFailing
	Score       int            `json:"score"`  // section C supporting signals, 0-5
	Metrics     SharpMetrics   `json:"metrics"`
	Categories  []CategoryStat `json:"categories,omitempty"`
	Signals     []string       `json:"signals,omitempty"`     // C signals that were met
	FailedRules []string       `json:"failedRules,omitempty"` // set when Status is failing
	Truncated   bool           `json:"truncated,omitempty"`   // judged on a capped history
	TriggeredBy string         `json:"triggeredBy"`
	AddedAt     string         `json:"addedAt"`
	CheckedAt   string         `json:"checkedAt"`
}

const (
	sharpStatusSharp   = "sharp"
	sharpStatusFailing = "failing"
)

// watchlistFile is the on-disk shape of the watchlist: whale wallets scouted
// from alerts, and sharps that passed the sharp filter.
type watchlistFile struct {
	Whales map[string]WatchlistEntry `json:"whales"`
	Sharps map[string]SharpEntry     `json:"sharps"`
}

// Watchlist is a mutex-guarded pair of wallet sets (whales and sharps)
// persisted to one JSON file, each keyed by lowercase wallet address.
type Watchlist struct {
	mu      sync.Mutex
	path    string
	wallets map[string]WatchlistEntry // whales
	sharps  map[string]SharpEntry
}

// LoadWatchlist reads the watchlist at path, creating an empty file when none
// exists so the user always has a watchlist.json to inspect.
func LoadWatchlist(path string) (*Watchlist, error) {
	wl := &Watchlist{path: path, wallets: make(map[string]WatchlistEntry), sharps: make(map[string]SharpEntry)}

	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if err := wl.save(); err != nil {
			return nil, fmt.Errorf("create watchlist: %w", err)
		}
		return wl, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read watchlist: %w", err)
	}

	// Refuse the pre-sharps layout rather than silently overwrite it on the
	// next save: its whales live under "wallets" instead of "whales".
	var legacy struct {
		Wallets map[string]json.RawMessage `json:"wallets"`
	}
	if err := json.Unmarshal(data, &legacy); err == nil && len(legacy.Wallets) > 0 {
		return nil, fmt.Errorf("watchlist %s uses the old format (top-level \"wallets\"); rename that key to \"whales\" or delete the file", path)
	}

	var f watchlistFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("parse watchlist %s: %w", path, err)
	}
	if f.Whales != nil {
		wl.wallets = f.Whales
	}
	if f.Sharps != nil {
		wl.sharps = f.Sharps
	}
	return wl, nil
}

// save writes the watchlist to disk. Callers must hold mu (or have exclusive
// access, as during LoadWatchlist).
func (wl *Watchlist) save() error {
	data, err := json.MarshalIndent(watchlistFile{Whales: wl.wallets, Sharps: wl.sharps}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(wl.path, append(data, '\n'), 0644)
}

// LenSharps returns the number of wallets in the sharps section.
func (wl *Watchlist) LenSharps() int {
	wl.mu.Lock()
	defer wl.mu.Unlock()
	return len(wl.sharps)
}

// GetSharp returns the sharps entry for a wallet and whether it exists.
func (wl *Watchlist) GetSharp(wallet string) (SharpEntry, bool) {
	wl.mu.Lock()
	defer wl.mu.Unlock()
	e, ok := wl.sharps[strings.ToLower(wallet)]
	return e, ok
}

// Sharps returns a copy of the sharps section.
func (wl *Watchlist) Sharps() map[string]SharpEntry {
	wl.mu.Lock()
	defer wl.mu.Unlock()
	out := make(map[string]SharpEntry, len(wl.sharps))
	for k, v := range wl.sharps {
		out[k] = v
	}
	return out
}

// UpsertSharp adds or refreshes a sharps entry and persists the file. AddedAt
// and the original TriggeredBy are preserved across updates. Returns whether
// the wallet is new to the section.
func (wl *Watchlist) UpsertSharp(e SharpEntry) (isNew bool, err error) {
	key := strings.ToLower(e.Wallet)
	e.Wallet = key
	now := time.Now().UTC().Format(time.RFC3339)

	wl.mu.Lock()
	defer wl.mu.Unlock()
	prev, ok := wl.sharps[key]
	if ok {
		e.AddedAt = prev.AddedAt
		if prev.TriggeredBy != "" {
			e.TriggeredBy = prev.TriggeredBy
		}
	} else {
		e.AddedAt = now
	}
	e.CheckedAt = now
	wl.sharps[key] = e
	return !ok, wl.save()
}

// Len returns the number of whale wallets currently on the watchlist.
func (wl *Watchlist) Len() int {
	wl.mu.Lock()
	defer wl.mu.Unlock()
	return len(wl.wallets)
}

// Get returns the entry for a wallet and whether it exists.
func (wl *Watchlist) Get(wallet string) (WatchlistEntry, bool) {
	wl.mu.Lock()
	defer wl.mu.Unlock()
	e, ok := wl.wallets[strings.ToLower(wallet)]
	return e, ok
}

// Upsert adds or refreshes a wallet entry and persists the file. AddedAt (and
// the original TriggeredBy) are preserved across updates. Returns whether the
// wallet is new to the list.
func (wl *Watchlist) Upsert(e WatchlistEntry) (isNew bool, err error) {
	key := strings.ToLower(e.Wallet)
	e.Wallet = key
	now := time.Now().UTC().Format(time.RFC3339)

	wl.mu.Lock()
	defer wl.mu.Unlock()
	prev, ok := wl.wallets[key]
	if ok {
		e.AddedAt = prev.AddedAt
		if prev.TriggeredBy != "" {
			e.TriggeredBy = prev.TriggeredBy
		}
	} else {
		e.AddedAt = now
	}
	e.UpdatedAt = now
	wl.wallets[key] = e
	return !ok, wl.save()
}

const (
	// scoutQueueSize bounds the pending-evaluation backlog. Overflow is
	// dropped — the wallet re-triggers on its next whale trade.
	scoutQueueSize = 64
	// rescoutAfter is how long before an already-evaluated wallet is
	// re-scouted when it trips another alert.
	rescoutAfter = 24 * time.Hour
)

// jobKind says what a queued wallet is being evaluated for.
type jobKind int

const (
	jobWhale jobKind = iota // resolved-history WATCH verdict -> whales section
	jobSharp                // sharp filter A+B -> sharps section
)

// scoutJob is one wallet queued for evaluation.
type scoutJob struct {
	kind        jobKind
	wallet      string
	triggeredBy string
}

// Scout evaluates whale wallets in the background and maintains the watchlist.
type Scout struct {
	client   *Client
	cfg      *Config
	wl       *Watchlist
	notifier *DiscordNotifier // nil when Discord notifications are off

	mu      sync.Mutex
	scouted map[string]time.Time // last evaluation attempt per kind+wallet (session-scoped)
	queue   chan scoutJob
}

// NewScout creates a Scout writing to the given watchlist. notifier may be nil.
func NewScout(client *Client, cfg *Config, wl *Watchlist, notifier *DiscordNotifier) *Scout {
	return &Scout{
		client:   client,
		cfg:      cfg,
		wl:       wl,
		notifier: notifier,
		scouted:  make(map[string]time.Time),
		queue:    make(chan scoutJob, scoutQueueSize),
	}
}

// Run processes scout jobs until ctx is cancelled. Jobs are handled serially:
// a full history build for an active wallet can mean thousands of rate-limited
// API calls, so one at a time keeps scouting from starving the alert poll loop.
func (s *Scout) Run(ctx context.Context) {
	// Saved sharps are re-checked on startup and then every RecheckInterval, so
	// a wallet that stopped qualifying is reported rather than silently kept.
	var recheck <-chan time.Time
	if s.cfg.Sharp.Enabled {
		s.queueSharpRechecks()
		every := s.cfg.Sharp.RecheckInterval.Duration
		if every <= 0 || every > time.Hour {
			every = time.Hour
		}
		t := time.NewTicker(every)
		defer t.Stop()
		recheck = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-recheck:
			s.queueSharpRechecks()
		case job := <-s.queue:
			switch job.kind {
			case jobSharp:
				s.evaluateSharp(ctx, job)
			default:
				s.evaluate(ctx, job)
			}
		}
	}
}

// queueSharpRechecks enqueues every saved sharp whose last check is older than
// the recheck interval (non-blocking; leftovers are picked up next tick).
func (s *Scout) queueSharpRechecks() {
	interval := s.cfg.Sharp.RecheckInterval.Duration
	for wallet, e := range s.wl.Sharps() {
		if t, err := time.Parse(time.RFC3339, e.CheckedAt); err == nil && time.Since(t) < interval {
			continue
		}
		if !s.markScouted(jobSharp, wallet) {
			continue
		}
		select {
		case s.queue <- scoutJob{kind: jobSharp, wallet: wallet, triggeredBy: e.TriggeredBy}:
		default:
			s.unmarkScouted(jobSharp, wallet)
		}
	}
}

// Consider queues the wallets behind fresh alerts for evaluation. The cheap
// track record already fetched during enrichment acts as a prefilter, so
// obviously unprofitable whales cost no extra API calls. Note the prefilter
// includes unrealized P&L, so a wallet must look strong on that blended view
// before the (expensive) resolved-only evaluation runs.
func (s *Scout) Consider(alerts []WhaleTrade) {
	for _, a := range alerts {
		ws := a.Context.WalletStats
		if ws == nil || ws.TotalPnl <= 0 {
			continue
		}
		wallet := strings.ToLower(a.Trade.Wallet)
		if wallet == "" {
			continue
		}
		// Whale watchlist: needs a strong blended win rate over a real sample.
		if ws.WinRate >= verdictWinRate && ws.Decided >= verdictMinSample {
			s.enqueue(scoutJob{kind: jobWhale, wallet: a.Trade.Wallet, triggeredBy: a.Market.Question})
		}
		// Sharps: edge, not win rate, is what matters (longshot buyers win
		// rarely), so the prefilter is only "profitable on a real position count".
		if s.cfg.Sharp.Enabled && ws.Positions >= s.cfg.Sharp.MinPositions {
			s.enqueue(scoutJob{kind: jobSharp, wallet: a.Trade.Wallet, triggeredBy: a.Market.Question})
		}
	}
}

// enqueue adds a job unless that wallet was evaluated for that purpose
// recently or the queue is full.
func (s *Scout) enqueue(job scoutJob) {
	key := strings.ToLower(job.wallet)
	if !s.markScouted(job.kind, key) {
		return
	}
	select {
	case s.queue <- job:
	default:
		// Queue full: unmark so the wallet is retried on its next alert.
		s.unmarkScouted(job.kind, key)
		slog.Debug("scout queue full, dropping", "wallet", shortID(key))
	}
}

func scoutKey(kind jobKind, wallet string) string {
	return fmt.Sprintf("%d:%s", kind, strings.ToLower(wallet))
}

// markScouted reports whether the wallet is due for evaluation and, when it is,
// records the attempt so concurrent alerts don't double-queue it.
func (s *Scout) markScouted(kind jobKind, wallet string) bool {
	k := scoutKey(kind, wallet)
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.scouted[k]; ok && time.Since(t) < rescoutAfter {
		return false
	}
	s.scouted[k] = time.Now()
	return true
}

// unmarkScouted clears a wallet's evaluation record so it can be re-queued.
func (s *Scout) unmarkScouted(kind jobKind, wallet string) {
	s.mu.Lock()
	delete(s.scouted, scoutKey(kind, wallet))
	s.mu.Unlock()
}

// evaluate runs the full resolved-history pipeline on one wallet. WATCH
// verdicts are added to the watchlist; wallets already on the list get their
// stats (and possibly a downgraded verdict) refreshed rather than removed, so
// the user sees a fading wallet instead of it silently disappearing.
func (s *Scout) evaluate(ctx context.Context, job scoutJob) {
	hist, _, err := buildWalletHistory(ctx, s.client, s.cfg, job.wallet)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("scout evaluation failed", "wallet", shortID(job.wallet), "error", err)
		}
		s.unmarkScouted(jobWhale, job.wallet)
		return
	}

	verdict := walletVerdict(hist)
	_, onList := s.wl.Get(job.wallet)
	if verdict != verdictWatch && !onList {
		slog.Info("scouted wallet, not watch-worthy",
			"wallet", shortID(job.wallet),
			"verdict", verdict,
			"resolved", hist.ResolvedCount,
			"pnl", hist.TotalRealizedPnl,
		)
		return
	}

	entry := WatchlistEntry{
		Wallet:      job.wallet,
		Verdict:     verdict,
		RealizedPnl: hist.TotalRealizedPnl,
		WinRate:     hist.OverallWinRate,
		ROI:         hist.ROI,
		Resolved:    hist.ResolvedCount,
		TriggeredBy: job.triggeredBy,
	}
	isNew, err := s.wl.Upsert(entry)
	if err != nil {
		slog.Warn("failed to persist watchlist", "error", err)
		return
	}

	if isNew {
		wallet := strings.ToLower(job.wallet)
		fmt.Printf("[scout] added %s to %s — $%+.2f P&L, %.0f%% win rate, %d resolved bets (triggered by: %s)\n",
			wallet, s.cfg.WatchlistFile,
			hist.TotalRealizedPnl, hist.OverallWinRate*100, hist.ResolvedCount, job.triggeredBy)

		roi := "n/a"
		if hist.TotalInvested > 0 {
			roi = fmt.Sprintf("%+.1f%%", hist.ROI*100)
		}
		s.notifier.NotifyEvent("🔭 New WATCH wallet scouted",
			fmt.Sprintf("Wallet: `%s`\nP&L: $%+.2f | Win rate: %.0f%% | ROI: %s | Resolved bets: %d\nTriggered by: %s\nFollow live: `./polytracker track --wallet=%s`",
				wallet, hist.TotalRealizedPnl, hist.OverallWinRate*100, roi, hist.ResolvedCount,
				job.triggeredBy, wallet),
			colorScout)
	} else {
		fmt.Printf("[scout] refreshed %s on %s — verdict %s, $%+.2f P&L, %.0f%% win rate\n",
			shortID(strings.ToLower(job.wallet)), s.cfg.WatchlistFile,
			verdict, hist.TotalRealizedPnl, hist.OverallWinRate*100)
	}
}

// sharpAction is what to do with a wallet after a sharp evaluation.
type sharpAction string

const (
	sharpAdd     sharpAction = "add"     // qualifies, not yet saved
	sharpRefresh sharpAction = "refresh" // qualifies, already saved
	sharpFail    sharpAction = "fail"    // saved but no longer qualifies: keep, mark failing
	sharpSkip    sharpAction = "skip"    // does not qualify, not saved: nothing to do
)

// decideSharp maps an evaluation result and the wallet's saved state to an
// action. A wallet is only ever added when it fully qualifies; a saved wallet
// that stops qualifying is marked failing, never deleted.
func decideSharp(qualifies, onList bool) sharpAction {
	switch {
	case qualifies && !onList:
		return sharpAdd
	case qualifies:
		return sharpRefresh
	case onList:
		return sharpFail
	default:
		return sharpSkip
	}
}

// newSharpEntry builds the persisted entry from an evaluation.
func newSharpEntry(wallet, triggeredBy string, res SharpResult, status string) SharpEntry {
	e := SharpEntry{
		Wallet:      wallet,
		Status:      status,
		Score:       res.Score,
		Metrics:     res.Metrics,
		Categories:  res.Categories,
		Truncated:   res.Truncated,
		TriggeredBy: triggeredBy,
	}
	for _, c := range res.C {
		if c.Pass {
			e.Signals = append(e.Signals, c.Name)
		}
	}
	if status == sharpStatusFailing {
		e.FailedRules = res.FailedRules()
	}
	return e
}

// evaluateSharp runs the sharp filter on one wallet. If any API call fails the
// wallet is neither added nor downgraded (the error is logged and the wallet is
// retried later): missing data never produces a save.
func (s *Scout) evaluateSharp(ctx context.Context, job scoutJob) {
	res, err := EvaluateWalletSharp(ctx, s.client, s.cfg, job.wallet, time.Now())
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("sharp evaluation failed, wallet not saved", "wallet", shortID(job.wallet), "error", err)
		}
		s.unmarkScouted(jobSharp, job.wallet)
		return
	}

	wallet := strings.ToLower(job.wallet)
	_, onList := s.wl.GetSharp(wallet)
	action := decideSharp(res.Qualifies, onList)
	switch action {
	case sharpSkip:
		slog.Info("scouted wallet, not sharp", "wallet", shortID(wallet), "failed", res.FailedRules())
		return
	case sharpAdd, sharpRefresh:
		isNew, err := s.wl.UpsertSharp(newSharpEntry(wallet, job.triggeredBy, res, sharpStatusSharp))
		if err != nil {
			slog.Warn("failed to persist sharps", "error", err)
			return
		}
		m := res.Metrics
		if isNew {
			fmt.Printf("[sharp] added %s to %s — %d entries, edge %+.3f, ROI %+.1f%%, score %d/5 (triggered by: %s)\n",
				wallet, s.cfg.WatchlistFile, m.Entries, m.Edge, m.ROI*100, res.Score, job.triggeredBy)
			s.notifier.NotifyEvent("🎯 New SHARP wallet",
				fmt.Sprintf("Wallet: `%s`\nEntries: %d | Edge: %+.3f | p=%.4f | ROI: %+.1f%% | Max DD: %.1f%%\nSignals: %d/5 %s\nTriggered by: %s\nFollow live: `./polytracker track --wallet=%s`",
					wallet, m.Entries, m.Edge, m.PValue, m.ROI*100, m.MaxDrawdown*100,
					res.Score, strings.Join(newSharpEntry(wallet, "", res, sharpStatusSharp).Signals, ", "),
					job.triggeredBy, wallet),
				colorSharp)
		} else {
			fmt.Printf("[sharp] re-checked %s — still sharp, edge %+.3f, ROI %+.1f%%, score %d/5\n",
				shortID(wallet), m.Edge, m.ROI*100, res.Score)
		}
	case sharpFail:
		if _, err := s.wl.UpsertSharp(newSharpEntry(wallet, job.triggeredBy, res, sharpStatusFailing)); err != nil {
			slog.Warn("failed to persist sharps", "error", err)
			return
		}
		reasons := strings.Join(res.FailedRules(), "; ")
		fmt.Printf("[sharp] %s no longer qualifies (kept in %s, status=failing): %s\n",
			wallet, s.cfg.WatchlistFile, reasons)
		s.notifier.NotifyEvent("⚠️ SHARP wallet failing re-check",
			fmt.Sprintf("Wallet: `%s`\nKept in the sharps list; delete it yourself if you agree.\nFailed: %s", wallet, truncate(reasons, 1500)),
			colorSharpFail)
	}
}
