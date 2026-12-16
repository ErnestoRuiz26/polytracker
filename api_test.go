package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseRetryAfter(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want time.Duration
	}{
		{"empty", "", 0},
		{"seconds", "3", 3 * time.Second},
		{"zero seconds", "0", 0},
		{"whitespace", "  5 ", 5 * time.Second},
		{"clamped to max", "600", maxRetryAfter},
		{"garbage", "soon", 0},
		{"negative", "-4", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseRetryAfter(tt.in); got != tt.want {
				t.Errorf("parseRetryAfter(%q) = %v, want %v", tt.in, got, tt.want)
			}
		})
	}
}

func TestShortID(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"shorter than limit", "0xabc", "0xabc"},
		{"exactly limit", strings.Repeat("a", shortIDLen), strings.Repeat("a", shortIDLen)},
		{"longer than limit", strings.Repeat("b", shortIDLen+10), strings.Repeat("b", shortIDLen)},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shortID(tt.in); got != tt.want {
				t.Errorf("shortID(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// testClient builds a Client whose URLs all point at the given test server and
// with no rate limiter (so retries are not throttled in tests).
func testClient(baseURL string) *Client {
	return NewClient(&Config{
		GammaBaseURL: baseURL,
		DataBaseURL:  baseURL,
		CLOBBaseURL:  baseURL,
		RateLimitRPS: 0,
	})
}

func TestGetJSONRetriesThenSucceeds(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"value":42}`))
	}))
	defer srv.Close()

	c := testClient(srv.URL)
	defer c.Close()

	var dest struct {
		Value int `json:"value"`
	}
	if err := c.getJSON(context.Background(), srv.URL, &dest); err != nil {
		t.Fatalf("expected success after retries, got %v", err)
	}
	if dest.Value != 42 {
		t.Errorf("decoded value = %d, want 42", dest.Value)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("server calls = %d, want 3 (500,500,200)", got)
	}
}

func TestGetJSONFailFastOnDNS(t *testing.T) {
	c := testClient("http://does-not-exist.invalid")
	defer c.Close()

	var dest map[string]any
	err := c.getJSON(context.Background(), "http://does-not-exist.invalid/x", &dest)
	if err == nil {
		t.Fatal("expected error on unresolvable host")
	}
	if !errors.Is(err, errNonRetryable) {
		t.Errorf("DNS error not classified non-retryable: %v", err)
	}
}

func TestGetJSONFailFastOn4xx(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := testClient(srv.URL)
	defer c.Close()

	var dest map[string]any
	err := c.getJSON(context.Background(), srv.URL, &dest)
	if err == nil {
		t.Fatal("expected error on 404")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("server calls = %d, want 1 (no retry on 4xx)", got)
	}
}

// Gamma's default order is id ascending (oldest, mostly dormant markets), so a
// capped pull must ask for the most-traded markets first.
func TestFetchActiveMarketsOrdersByVolume(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	if _, err := testClient(srv.URL).FetchActiveMarkets(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"order=volume24hr", "ascending=false"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}
}
