package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gofiber/fiber/v3"
)

const ladderFixture = `{"entries":[
	{"rank":2,"bot":"yami","rating":2258,"games":60,"wins":7,"losses":6,"draws":47},
	{"rank":1,"bot":"kintsugi","rating":2328,"games":83,"wins":44,"losses":7,"draws":32},
	{"rank":1,"bot":"kintsugi","rating":1,"games":1,"wins":1,"losses":0,"draws":0},
	{"rank":3,"bot":"bad bot!","rating":2000,"games":1,"wins":1,"losses":0,"draws":0},
	{"rank":4,"bot":"negative","rating":2000,"games":-1,"wins":0,"losses":0,"draws":0},
	{"rank":5,"bot":"impossible","rating":2000,"games":1,"wins":2,"losses":0,"draws":0}
]}`

const liveFixture = `{"live":[
	{"id":"m_1","ladder":"public","status":"running",
	 "a":{"bot":"iron-fox"},"b":{"bot":"taro-armor"},
	 "watch_url":"https://battle.training/watch?match=m_1"},
	{"id":"","ladder":"public","status":"running",
	 "a":{"bot":"ghost"},"b":{"bot":"nobody"},"watch_url":""}
]}`

// newTestApp wires the app to a hermetic stub upstream. Tests never touch
// the real battle.training API or a fixed port.
func newTestApp(t *testing.T, handler http.HandlerFunc) (*fiber.App, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		handler(w, r)
	}))
	t.Cleanup(upstream.Close)

	up, err := newUpstream(upstream.URL, upstream.Client())
	if err != nil {
		t.Fatalf("newUpstream: %v", err)
	}
	return newApp(up), &calls
}

func stubAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/api/ladder":
		_, _ = io.WriteString(w, ladderFixture)
	case r.URL.Path == "/api/live":
		_, _ = io.WriteString(w, liveFixture)
	case strings.HasPrefix(r.URL.Path, "/api/bots/"):
		name := strings.TrimPrefix(r.URL.Path, "/api/bots/")
		if name == "missing" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"no such bot"}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"name":%q,"theaters":{"armor":{"rank":1}}}`, name)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func get(t *testing.T, app *fiber.App, path string) (int, []byte) {
	t.Helper()
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
	if err != nil {
		t.Fatalf("app.Test %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, body
}

func TestLadderSummarizesAndSorts(t *testing.T) {
	app, _ := newTestApp(t, stubAPI)
	status, body := get(t, app, "/ladder?limit=10")
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", status, body)
	}
	var payload struct {
		Entries []ladderRow `json:"entries"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Entries) != 2 {
		t.Fatalf("expected 2 valid entries, got %d: %s", len(payload.Entries), body)
	}
	if payload.Entries[0].Bot != "kintsugi" || payload.Entries[1].Bot != "yami" {
		t.Fatalf("entries not sorted by rank: %+v", payload.Entries)
	}
	if payload.Entries[0].WinRate <= 0.53 || payload.Entries[0].WinRate >= 0.54 {
		t.Fatalf("unexpected win_rate: %v", payload.Entries[0].WinRate)
	}
}

func TestLadderLimitValidation(t *testing.T) {
	app, _ := newTestApp(t, stubAPI)
	for _, path := range []string{
		"/ladder?limit=0", "/ladder?limit=-1", "/ladder?limit=101",
		"/ladder?limit=abc", "/ladder?limit=1.5", "/live?limit=",
	} {
		if status, _ := get(t, app, path); status != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d", path, status)
		}
	}
	if status, _ := get(t, app, "/ladder?limit=1"); status != http.StatusOK {
		t.Fatalf("limit=1: expected 200, got %d", status)
	}
}

func TestLadderIsCached(t *testing.T) {
	app, calls := newTestApp(t, stubAPI)
	for range 3 {
		if status, _ := get(t, app, "/ladder"); status != http.StatusOK {
			t.Fatalf("expected 200, got %d", status)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 upstream call thanks to cache, got %d", got)
	}
}

func TestBotLookupAndNameValidation(t *testing.T) {
	app, calls := newTestApp(t, stubAPI)

	status, body := get(t, app, "/bots/kintsugi")
	if status != http.StatusOK || !strings.Contains(string(body), `"kintsugi"`) {
		t.Fatalf("expected bot record, got %d: %s", status, body)
	}

	if status, _ := get(t, app, "/bots/missing"); status != http.StatusNotFound {
		t.Fatalf("missing bot: expected 404, got %d", status)
	}

	before := calls.Load()
	for _, path := range []string{
		"/bots/-leading-dash",
		"/bots/has%20space",
		"/bots/" + strings.Repeat("a", 65),
	} {
		if status, _ := get(t, app, path); status != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d", path, status)
		}
	}
	if calls.Load() != before {
		t.Fatal("invalid bot names must not reach the upstream")
	}
}

func TestLiveSummarizes(t *testing.T) {
	app, _ := newTestApp(t, stubAPI)
	status, body := get(t, app, "/live")
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", status, body)
	}
	var payload struct {
		Live []liveRow `json:"live"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(payload.Live) != 1 || payload.Live[0].BotA != "iron-fox" {
		t.Fatalf("unexpected live rows: %+v", payload.Live)
	}
}

func TestUpstreamFailuresBecome502(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"server error": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"secret":"do not leak"}`)
		},
		"invalid json": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `not json`)
		},
		"missing entries": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"nope":[]}`)
		},
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			app, _ := newTestApp(t, handler)
			status, body := get(t, app, "/ladder")
			if status != http.StatusBadGateway {
				t.Fatalf("expected 502, got %d: %s", status, body)
			}
			if strings.Contains(string(body), "do not leak") {
				t.Fatalf("upstream body leaked to client: %s", body)
			}
		})
	}
}

func TestNewUpstreamRejectsBadBaseURL(t *testing.T) {
	for _, base := range []string{
		"ftp://api.battle.training",
		"https://user:pass@api.battle.training",
		"://missing-scheme",
		"",
	} {
		if _, err := newUpstream(base, nil); err == nil {
			t.Fatalf("expected error for base URL %q", base)
		}
	}
}
