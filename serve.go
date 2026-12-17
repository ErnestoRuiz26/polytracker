package main

// serve.go — `serve` command: a local, read-mostly web dashboard over the
// files polytracker already writes (watchlist.json, the alert archive and
// session logs, the backfill table). Stdlib net/http, one embedded page.
//
// Security: binds 127.0.0.1 by default and rejects requests whose Host header
// isn't a loopback name (blocks DNS-rebinding pages from reading the data).
// The only state-changing endpoint (run backfill) requires a custom header, so
// a cross-site form or fetch can't trigger it without a CORS preflight we
// never approve.

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/index.html
var webFS embed.FS

// dashboard holds the server's shared state.
type dashboard struct {
	client *Client
	cfg    *Config

	mu         sync.Mutex
	running    bool
	lastRun    time.Time
	lastErr    string
	allowHosts map[string]bool
}

// RunServe starts the dashboard and blocks until ctx is cancelled. refresh > 0
// re-runs the backfill in the background on that interval.
func RunServe(ctx context.Context, client *Client, cfg *Config, addr string, refresh time.Duration) error {
	d := &dashboard{client: client, cfg: cfg, allowHosts: allowedHosts(addr)}

	srv := &http.Server{
		Addr:              addr,
		Handler:           d.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	if host, _, _ := net.SplitHostPort(addr); !isLoopbackHost(host) {
		fmt.Fprintf(os.Stderr, "WARNING: dashboard bound to %s, reachable beyond this machine. It has no authentication.\n", addr)
	}
	fmt.Printf("Dashboard: http://%s  (Ctrl-C to stop)\n", displayAddr(ln.Addr().String()))

	if refresh > 0 {
		go d.refreshLoop(ctx, refresh)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func (d *dashboard) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", d.handleIndex)
	mux.HandleFunc("GET /api/status", d.handleStatus)
	mux.HandleFunc("GET /api/watchlist", d.handleWatchlist)
	mux.HandleFunc("GET /api/alerts", d.handleAlerts)
	mux.HandleFunc("GET /api/backfill", d.handleBackfill)
	mux.HandleFunc("POST /api/backfill/run", d.handleRunBackfill)
	return d.hostGuard(mux)
}

// hostGuard rejects requests whose Host isn't one we listen as (anti DNS
// rebinding), and sets conservative headers.
func (d *dashboard) hostGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !d.allowHosts[strings.ToLower(host)] {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// allowedHosts is the set of Host header names accepted: loopback names, plus
// the bound host when it's an explicit non-wildcard address.
func allowedHosts(addr string) map[string]bool {
	m := map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}
	if h, _, err := net.SplitHostPort(addr); err == nil && h != "" && h != "0.0.0.0" && h != "::" {
		m[strings.ToLower(h)] = true
	}
	if h, _, err := net.SplitHostPort(addr); err == nil && (h == "" || h == "0.0.0.0" || h == "::") {
		if name, err := os.Hostname(); err == nil {
			m[strings.ToLower(name)] = true
		}
	}
	return m
}

func isLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func displayAddr(a string) string {
	if h, p, err := net.SplitHostPort(a); err == nil && (h == "0.0.0.0" || h == "::") {
		return net.JoinHostPort("127.0.0.1", p)
	}
	return a
}

func (d *dashboard) handleIndex(w http.ResponseWriter, _ *http.Request) {
	page, err := webFS.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "page missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy",
		"default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'")
	_, _ = w.Write(page)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}

func fileMTime(path string) string {
	if fi, err := os.Stat(path); err == nil {
		return fi.ModTime().UTC().Format(time.RFC3339)
	}
	return ""
}

func (d *dashboard) handleStatus(w http.ResponseWriter, _ *http.Request) {
	d.mu.Lock()
	defer d.mu.Unlock()
	last := ""
	if !d.lastRun.IsZero() {
		last = d.lastRun.UTC().Format(time.RFC3339)
	}
	writeJSON(w, map[string]any{
		"watchlistFile":    d.cfg.WatchlistFile,
		"watchlistUpdated": fileMTime(d.cfg.WatchlistFile),
		"archiveFile":      d.cfg.AlertArchiveFile,
		"archiveUpdated":   fileMTime(d.cfg.AlertArchiveFile),
		"backfillFile":     d.cfg.BackfillFile,
		"backfillUpdated":  fileMTime(d.cfg.BackfillFile),
		"backfillRunning":  d.running,
		"lastRun":          last,
		"lastError":        d.lastErr,
	})
}

// handleWatchlist reads watchlist.json fresh on every request (the tracker may
// be updating it) without creating it, and returns both sections as lists.
func (d *dashboard) handleWatchlist(w http.ResponseWriter, _ *http.Request) {
	type resp struct {
		Whales  []WatchlistEntry `json:"whales"`
		Sharps  []SharpEntry     `json:"sharps"`
		Updated string           `json:"updated"`
		Error   string           `json:"error,omitempty"`
	}
	out := resp{Whales: []WatchlistEntry{}, Sharps: []SharpEntry{}, Updated: fileMTime(d.cfg.WatchlistFile)}
	data, err := os.ReadFile(d.cfg.WatchlistFile)
	if err != nil {
		if !os.IsNotExist(err) {
			out.Error = err.Error()
		}
		writeJSON(w, out)
		return
	}
	var f watchlistFile
	if err := json.Unmarshal(data, &f); err != nil {
		out.Error = "parse watchlist: " + err.Error()
		writeJSON(w, out)
		return
	}
	for _, e := range f.Whales {
		out.Whales = append(out.Whales, e)
	}
	for _, e := range f.Sharps {
		out.Sharps = append(out.Sharps, e)
	}
	sort.Slice(out.Whales, func(i, j int) bool { return out.Whales[i].RealizedPnl > out.Whales[j].RealizedPnl })
	sort.Slice(out.Sharps, func(i, j int) bool {
		a, b := out.Sharps[i], out.Sharps[j]
		if a.Status != b.Status {
			return a.Status == sharpStatusSharp
		}
		return a.Metrics.Z > b.Metrics.Z
	})
	writeJSON(w, out)
}

// handleAlerts returns recorded alerts newest first (?limit=, default 500).
func (d *dashboard) handleAlerts(w http.ResponseWriter, r *http.Request) {
	limit := 500
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = min(v, 5000)
	}
	alerts, err := loadAlerts(d.cfg.AlertArchiveFile, "logs")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	total := len(alerts)
	// loadAlerts is oldest first; reverse and cap.
	out := make([]WhaleTrade, 0, min(limit, total))
	for i := total - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, alerts[i])
	}
	writeJSON(w, map[string]any{"total": total, "alerts": out})
}

func (d *dashboard) handleBackfill(w http.ResponseWriter, _ *http.Request) {
	t, err := loadBackfillTable(d.cfg.BackfillFile)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if t.Rows == nil {
		t.Rows = []BackfillRow{}
	}
	writeJSON(w, map[string]any{
		"generatedAt": t.GeneratedAt,
		"rows":        t.Rows,
		"summary":     summarizeBackfill(t.Rows),
	})
}

// handleRunBackfill starts a backfill in the background. Requires the
// X-Polytracker header (see file comment).
func (d *dashboard) handleRunBackfill(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Polytracker") != "1" {
		http.Error(w, "missing header", http.StatusForbidden)
		return
	}
	started := d.startBackfill(context.WithoutCancel(r.Context()))
	writeJSON(w, map[string]any{"started": started})
}

// startBackfill runs one backfill unless one is already in flight.
func (d *dashboard) startBackfill(ctx context.Context) bool {
	d.mu.Lock()
	if d.running {
		d.mu.Unlock()
		return false
	}
	d.running = true
	d.mu.Unlock()

	go func() {
		_, err := updateBackfill(ctx, d.client, BackfillOptions{
			ArchivePath: d.cfg.AlertArchiveFile,
			LogDir:      "logs",
			OutPath:     d.cfg.BackfillFile,
		})
		d.mu.Lock()
		d.running = false
		d.lastRun = time.Now()
		d.lastErr = ""
		if err != nil {
			d.lastErr = err.Error()
			slog.Warn("dashboard backfill failed", "error", err)
		}
		d.mu.Unlock()
	}()
	return true
}

func (d *dashboard) refreshLoop(ctx context.Context, every time.Duration) {
	d.startBackfill(ctx)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.startBackfill(ctx)
		}
	}
}
