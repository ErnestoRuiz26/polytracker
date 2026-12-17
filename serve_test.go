package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testDashboard(t *testing.T) (*dashboard, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := &Config{
		WatchlistFile:    filepath.Join(dir, "watchlist.json"),
		AlertArchiveFile: filepath.Join(dir, "alerts.jsonl"),
		BackfillFile:     filepath.Join(dir, "backfill.json"),
	}
	return &dashboard{cfg: cfg, client: testClient("http://127.0.0.1:1"), allowHosts: allowedHosts("127.0.0.1:8787", nil)}, dir
}

func serveReq(d *dashboard, method, path, host string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Host = host
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	d.routes().ServeHTTP(rec, req)
	return rec
}

func TestServeRejectsForeignHost(t *testing.T) {
	d, _ := testDashboard(t)
	if rec := serveReq(d, "GET", "/api/status", "evil.example.com", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("foreign host: %d", rec.Code)
	}
	if rec := serveReq(d, "GET", "/api/status", "localhost:8787", nil); rec.Code != http.StatusOK {
		t.Fatalf("localhost: %d", rec.Code)
	}
}

func TestServeIndexAndEmptyData(t *testing.T) {
	d, _ := testDashboard(t)
	rec := serveReq(d, "GET", "/", "127.0.0.1:8787", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<title>Polytracker</title>") {
		t.Fatalf("index: %d", rec.Code)
	}
	for _, p := range []string{"/api/watchlist", "/api/alerts", "/api/backfill"} {
		rec := serveReq(d, "GET", p, "127.0.0.1:8787", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s with no files: %d %s", p, rec.Code, rec.Body.String())
		}
	}
	// The watchlist must not be created as a side effect of viewing it.
	if _, err := os.Stat(d.cfg.WatchlistFile); !os.IsNotExist(err) {
		t.Fatal("watchlist file was created by a GET")
	}
}

func TestServeWatchlistSortsSharps(t *testing.T) {
	d, _ := testDashboard(t)
	f := watchlistFile{
		Whales: map[string]WatchlistEntry{"0xa": {Wallet: "0xa", RealizedPnl: 10}},
		Sharps: map[string]SharpEntry{
			"0x1": {Wallet: "0x1", Status: sharpStatusFailing, Metrics: SharpMetrics{Z: 9}},
			"0x2": {Wallet: "0x2", Status: sharpStatusSharp, Metrics: SharpMetrics{Z: 2}},
			"0x3": {Wallet: "0x3", Status: sharpStatusSharp, Metrics: SharpMetrics{Z: 4}},
		},
	}
	data, _ := json.Marshal(f)
	_ = os.WriteFile(d.cfg.WatchlistFile, data, 0644)

	rec := serveReq(d, "GET", "/api/watchlist", "127.0.0.1", nil)
	var got struct {
		Whales []WatchlistEntry `json:"whales"`
		Sharps []SharpEntry     `json:"sharps"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	order := []string{got.Sharps[0].Wallet, got.Sharps[1].Wallet, got.Sharps[2].Wallet}
	if strings.Join(order, ",") != "0x3,0x2,0x1" || len(got.Whales) != 1 {
		t.Fatalf("sharp order %v whales %d", order, len(got.Whales))
	}
}

func TestServeRunBackfillNeedsHeader(t *testing.T) {
	d, _ := testDashboard(t)
	if rec := serveReq(d, "POST", "/api/backfill/run", "127.0.0.1", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("no header: %d", rec.Code)
	}
	if rec := serveReq(d, "GET", "/api/backfill/run", "127.0.0.1", map[string]string{"X-Polytracker": "1"}); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET run: %d", rec.Code)
	}
}

func TestAllowedHostsWildcardIncludesLANNames(t *testing.T) {
	m := allowedHosts("0.0.0.0:8787", []string{"Jetson.tailnet.ts.net"})
	for _, ip := range localIPs() {
		if !m[ip.String()] {
			t.Fatalf("interface IP %s not allowed", ip)
		}
	}
	if name, err := os.Hostname(); err == nil {
		short := strings.ToLower(strings.SplitN(name, ".", 2)[0])
		if !m[short] || !m[short+".local"] {
			t.Fatalf("hostname %q / .local not allowed", short)
		}
	}
	if !m["jetson.tailnet.ts.net"] {
		t.Fatal("--allow-host name not allowed (case-insensitive)")
	}
	if m["evil.example.com"] {
		t.Fatal("arbitrary host allowed")
	}
}

func TestAllowedHostsLoopbackBindStaysLocal(t *testing.T) {
	m := allowedHosts("127.0.0.1:8787", nil)
	for _, ip := range localIPs() {
		if !ip.IsLoopback() && m[ip.String()] {
			t.Fatalf("LAN IP %s allowed on loopback bind", ip)
		}
	}
}

func TestIsVirtualIface(t *testing.T) {
	for _, n := range []string{"docker0", "br-3f2a", "veth12ab", "virbr0"} {
		if !isVirtualIface(n) {
			t.Fatalf("%s should be virtual", n)
		}
	}
	for _, n := range []string{"eth0", "wlan0", "en0", "l4tbr0", "tailscale0"} {
		if isVirtualIface(n) {
			t.Fatalf("%s should not be virtual", n)
		}
	}
}
