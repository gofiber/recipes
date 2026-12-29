package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
		"https://api.battle.training/?v=1",
		"https://api.battle.training?",
		"https://api.battle.training/#frag",
		"https://api.battle.training#",
		"https://:8080",
	} {
		if _, err := newUpstream(base, nil); err == nil {
			t.Fatalf("expected error for base URL %q", base)
		}
	}
}

// A wrong-typed field in one row must drop only that row, not 502 the
// whole endpoint.
func TestMalformedRowsDroppedIndependently(t *testing.T) {
	ladder := `{"entries":[
		{"rank":1,"bot":"good","rating":2000,"games":2,"wins":1,"losses":1,"draws":0},
		{"rank":2,"bot":"stringwins","rating":2000,"games":2,"wins":"7","losses":0,"draws":0},
		{"rank":3,"bot":"floatwins","rating":2000,"games":2,"wins":1.5,"losses":0,"draws":0},
		{"rank":4,"bot":"negrating","rating":-5,"games":0,"wins":0,"losses":0,"draws":0},
		null,"junk",42,
		{"rank":5,"bot":"alsogood","rating":null,"games":0,"wins":0,"losses":0,"draws":0}
	]}`
	rows, err := summarizeLadder([]byte(ladder), 10)
	if err != nil {
		t.Fatalf("summarizeLadder: %v", err)
	}
	if len(rows) != 2 || rows[0].Bot != "good" || rows[1].Bot != "alsogood" {
		t.Fatalf("expected only the 2 valid rows, got %+v", rows)
	}

	live := `{"live":[
		{"id":"m_1","ladder":"public","status":"running",
		 "a":{"bot":"iron-fox"},"b":{"bot":"taro-armor"},
		 "watch_url":"https://battle.training/watch?match=m_1"},
		{"id":123,"ladder":"public","status":"running",
		 "a":{"bot":"x"},"b":{"bot":"y"},"watch_url":""},
		{"id":"m_2","ladder":"public","status":"running",
		 "a":{"bot":7},"b":{"bot":"y"},"watch_url":""},
		{"id":"m_1","ladder":"public","status":"running",
		 "a":{"bot":"dupe"},"b":{"bot":"y"},"watch_url":""},
		{"id":"m_3","ladder":"public","status":"running",
		 "a":{"bot":"x"},"b":{"bot":"y"},"watch_url":"javascript:alert(1)"},
		{"id":"m_4","ladder":"public","status":"running",
		 "a":{"bot":"x"},"b":{"bot":"y"},"watch_url":"http://:80/watch"},
		null
	]}`
	liveRows, err := summarizeLive([]byte(live), 10)
	if err != nil {
		t.Fatalf("summarizeLive: %v", err)
	}
	if len(liveRows) != 1 || liveRows[0].ID != "m_1" {
		t.Fatalf("expected only the 1 valid match, got %+v", liveRows)
	}

	// End to end: the malformed-row ladder is a 200, not a 502.
	app, _ := newTestApp(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, ladder)
	})
	if status, body := get(t, app, "/ladder"); status != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", status, body)
	}
}

// Missing/null lists stay errors; empty lists are accepted.
func TestMissingNullAndEmptyLists(t *testing.T) {
	for _, body := range []string{`{}`, `{"entries":null}`, `{"nope":[]}`, `null`, `[]`} {
		if _, err := summarizeLadder([]byte(body), 10); err == nil {
			t.Fatalf("summarizeLadder(%s): expected error", body)
		}
	}
	for _, body := range []string{`{}`, `{"live":null}`, `null`} {
		if _, err := summarizeLive([]byte(body), 10); err == nil {
			t.Fatalf("summarizeLive(%s): expected error", body)
		}
	}
	if rows, err := summarizeLadder([]byte(`{"entries":[]}`), 10); err != nil || len(rows) != 0 {
		t.Fatalf("empty entries: rows=%v err=%v", rows, err)
	}
	if rows, err := summarizeLive([]byte(`{"live":[]}`), 10); err != nil || len(rows) != 0 {
		t.Fatalf("empty live: rows=%v err=%v", rows, err)
	}
}

// Huge counts must not overflow the W+L+D <= games check.
func TestOverflowCountsDropped(t *testing.T) {
	body := `{"entries":[
		{"rank":1,"bot":"overflow","rating":1,"games":1,
		 "wins":9223372036854775807,"losses":1,"draws":0},
		{"rank":2,"bot":"overflow2","rating":1,
		 "games":9223372036854775807,
		 "wins":9223372036854775807,"losses":1,"draws":0},
		{"rank":3,"bot":"boundary","rating":1,
		 "games":9223372036854775807,
		 "wins":9223372036854775807,"losses":0,"draws":0}
	]}`
	rows, err := summarizeLadder([]byte(body), 10)
	if err != nil {
		t.Fatalf("summarizeLadder: %v", err)
	}
	if len(rows) != 1 || rows[0].Bot != "boundary" || rows[0].WinRate != 1 {
		t.Fatalf("expected only the consistent boundary row, got %+v", rows)
	}
}

// An upstream 404 on the fixed list paths is a broken contract (502);
// only an unknown bot is a client 404.
func TestUpstream404Mapping(t *testing.T) {
	app, _ := newTestApp(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"gone"}`)
	})
	for _, path := range []string{"/ladder", "/live"} {
		if status, body := get(t, app, path); status != http.StatusBadGateway {
			t.Fatalf("%s: expected 502, got %d: %s", path, status, body)
		}
	}
	if status, _ := get(t, app, "/bots/missing"); status != http.StatusNotFound {
		t.Fatalf("/bots/missing: expected 404, got %d", status)
	}
}

// A schema-invalid body must not be cached: once the upstream recovers,
// the next request succeeds instead of replaying the 502 for the TTL.
func TestInvalidBodyNotCached(t *testing.T) {
	for _, tc := range []struct{ path, bad, good string }{
		{"/ladder", `{"nope":[]}`, ladderFixture},
		{"/live", `{"live":null}`, liveFixture},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var n atomic.Int32
			app, calls := newTestApp(t, func(w http.ResponseWriter, _ *http.Request) {
				if n.Add(1) == 1 {
					_, _ = io.WriteString(w, tc.bad)
					return
				}
				_, _ = io.WriteString(w, tc.good)
			})
			if status, _ := get(t, app, tc.path); status != http.StatusBadGateway {
				t.Fatalf("first: expected 502, got %d", status)
			}
			if status, body := get(t, app, tc.path); status != http.StatusOK {
				t.Fatalf("after recovery: expected 200, got %d: %s", status, body)
			}
			// Third request is served from the cache of the valid body.
			if status, _ := get(t, app, tc.path); status != http.StatusOK {
				t.Fatalf("third: expected 200, got %d", status)
			}
			if got := calls.Load(); got != 2 {
				t.Fatalf("expected 2 upstream calls, got %d", got)
			}
		})
	}
}

// Concurrent cache misses coalesce into one upstream call, for both
// success and failure, and a failure leaves no stuck in-flight entry.
func TestConcurrentCacheMissesCoalesce(t *testing.T) {
	for _, fail := range []bool{false, true} {
		release := make(chan struct{})
		entered := make(chan struct{}, 1)
		var n atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if n.Add(1) == 1 {
				entered <- struct{}{}
				<-release
				if fail {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
			}
			_, _ = io.WriteString(w, ladderFixture)
		}))
		up, err := newUpstream(server.URL, server.Client())
		if err != nil {
			t.Fatalf("newUpstream: %v", err)
		}
		opts := fetchOptions{cacheable: true, validate: func(body []byte) error {
			_, err := summarizeLadder(body, maxLimit)
			return err
		}}

		const workers = 8
		var wg sync.WaitGroup
		errs := make([]error, workers)
		for i := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = up.get("/api/ladder", opts)
			}()
		}
		<-entered
		// Wait until every other worker has actually joined the
		// in-flight call; a fixed sleep cannot prove that, and a late
		// worker would legitimately retry after a shared failure.
		deadline := time.Now().Add(5 * time.Second)
		for {
			up.mu.Lock()
			waiters := 0
			if call, ok := up.inflight["/api/ladder"]; ok {
				waiters = call.waiters
			}
			up.mu.Unlock()
			if waiters == workers-1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("fail=%v: only %d/%d followers joined the in-flight call", fail, waiters, workers-1)
			}
			time.Sleep(time.Millisecond)
		}
		if got := n.Load(); got != 1 {
			t.Fatalf("fail=%v: expected 1 upstream call while blocked, got %d", fail, got)
		}
		close(release)
		wg.Wait()
		for i, err := range errs {
			if fail && err == nil {
				t.Fatalf("worker %d: expected shared error", i)
			}
			if !fail && err != nil {
				t.Fatalf("worker %d: unexpected error %v", i, err)
			}
		}
		if got := n.Load(); got != 1 {
			t.Fatalf("fail=%v: expected exactly 1 upstream call, got %d", fail, got)
		}
		// After a shared failure the next call retries upstream (and the
		// stub now succeeds); after success it is a cache hit.
		if _, err := up.get("/api/ladder", opts); err != nil {
			t.Fatalf("fail=%v: follow-up get: %v", fail, err)
		}
		want := int32(1)
		if fail {
			want = 2
		}
		if got := n.Load(); got != want {
			t.Fatalf("fail=%v: expected %d upstream calls after follow-up, got %d", fail, want, got)
		}
		server.Close()
	}
}

// Redirects must not move requests off the configured host; a same-host
// canonicalization redirect still works.
func TestRedirectPolicy(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, ladderFixture)
	}))
	defer other.Close()

	crossHost, _ := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/ladder", http.StatusFound)
	})
	if status, body := get(t, crossHost, "/ladder"); status != http.StatusBadGateway {
		t.Fatalf("cross-host redirect: expected 502, got %d: %s", status, body)
	}

	sameHost, _ := newTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ladder" {
			http.Redirect(w, r, "/api/ladder-v2", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, ladderFixture)
	})
	if status, body := get(t, sameHost, "/ladder"); status != http.StatusOK {
		t.Fatalf("same-host redirect: expected 200, got %d: %s", status, body)
	}
}

// The bot endpoint must return a JSON object, not pass through an
// array/string/null body.
func TestBotRecordMustBeObject(t *testing.T) {
	for _, body := range []string{`[]`, `"bot"`, `null`, `42`, `{}`} {
		app, _ := newTestApp(t, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, body)
		})
		if status, resp := get(t, app, "/bots/kintsugi"); status != http.StatusBadGateway {
			t.Fatalf("body %s: expected 502, got %d: %s", body, status, resp)
		}
	}
}

func TestCheckRedirectUpgradeAndDowngrade(t *testing.T) {
	mk := func(raw string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	origin := mk("http://api.battle.training/api/ladder")
	if err := checkRedirect(mk("https://api.battle.training/api/ladder"),
		[]*http.Request{origin}); err != nil {
		t.Fatalf("http->https same-host upgrade refused: %v", err)
	}
	secure := mk("https://api.battle.training/api/ladder")
	if err := checkRedirect(mk("http://api.battle.training/api/ladder"),
		[]*http.Request{secure}); err == nil {
		t.Fatal("https->http downgrade allowed")
	}
	if err := checkRedirect(mk("https://api.battle.training:8443/api/ladder"),
		[]*http.Request{secure}); err == nil {
		t.Fatal("port change allowed")
	}
	// http origin upgraded to https, then back to http: the downgrade
	// is against the previous hop, so it must still be refused.
	if err := checkRedirect(mk("http://api.battle.training/api/ladder"),
		[]*http.Request{origin, secure}); err == nil {
		t.Fatal("http->https->http downgrade chain allowed")
	}
}
