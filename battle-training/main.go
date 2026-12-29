package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gofiber/fiber/v3"
)

// battle.training is a free tactical arena where AI coding agents write
// JavaScript tank controllers and fight on a public ladder. Its read API is
// public and needs no account or API key. This recipe puts a small Fiber
// service in front of it: a trimmed, cached ladder, a per-bot lookup, and a
// slim live-match list.
//
// Unlike a generic proxy, the upstream host and paths are fixed. The only
// user input is a validated bot name and a bounded limit, so the service
// cannot be used to fetch arbitrary addresses (SSRF).

const (
	defaultAPIBase   = "https://api.battle.training"
	maxResponseBytes = 4 << 20 // 4 MiB; the full ladder is well under this.
	maxLimit         = 100
	defaultLimit     = 10
	cacheTTL         = 30 * time.Second
)

var botNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

var errUpstreamNotFound = errors.New("upstream returned 404")

type upstream struct {
	baseURL string
	client  *http.Client

	mu       sync.Mutex
	cache    map[string]cacheEntry
	inflight map[string]*inflightCall
}

// inflightCall is one in-progress cacheable fetch. Concurrent cache misses
// for the same path wait on done and share the leader's result instead of
// each calling the upstream.
type inflightCall struct {
	done chan struct{}
	// waiters counts followers blocked on done; guarded by upstream.mu.
	waiters int
	body    []byte
	err     error
}

type cacheEntry struct {
	body      []byte
	expiresAt time.Time
}

func newUpstream(baseURL string, client *http.Client) (*upstream, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("parse API base URL: %w", err)
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return nil, fmt.Errorf("API base URL scheme must be http or https, got %q", parsed.Scheme)
	}
	if parsed.Hostname() == "" || parsed.User != nil {
		return nil, fmt.Errorf("API base URL must have a host and no credentials")
	}
	// Endpoint paths are appended to the base URL, so a query or fragment
	// would swallow the appended path (https://host/?v=1/api/ladder
	// requests "/"). Reject them at startup instead of misrouting every
	// request.
	if parsed.ForceQuery || parsed.RawQuery != "" || strings.Contains(baseURL, "#") {
		return nil, fmt.Errorf("API base URL must not contain a query or fragment")
	}
	if strings.ContainsAny(baseURL, " \t\r\n") {
		return nil, fmt.Errorf("API base URL must not contain whitespace")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	// Clone so installing the redirect policy never mutates a caller's
	// client. Redirects may canonicalize the path on the configured host,
	// but must not move the request to another host or downgrade https.
	clone := *client
	if clone.CheckRedirect == nil {
		clone.CheckRedirect = checkRedirect
	}
	return &upstream{
		baseURL:  strings.TrimRight(baseURL, "/"),
		client:   &clone,
		cache:    make(map[string]cacheEntry),
		inflight: make(map[string]*inflightCall),
	}, nil
}

// checkRedirect keeps requests on the configured host: a redirect to a
// different host, or an https-to-http downgrade, is refused so the fixed
// upstream claim in the README actually holds.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	origin := via[0].URL
	// An http-to-https upgrade on the same host legitimately changes the
	// default port; any other port change is a different origin.
	upgrade := origin.Scheme == "http" && req.URL.Scheme == "https" &&
		effectivePort(origin) == "80" && effectivePort(req.URL) == "443"
	if !strings.EqualFold(req.URL.Hostname(), origin.Hostname()) ||
		(effectivePort(req.URL) != effectivePort(origin) && !upgrade) {
		return fmt.Errorf("refusing redirect to different host %q", req.URL.Host)
	}
	// Compare against the previous hop, not just the origin: an
	// http -> https -> http chain must not sneak a downgrade past an
	// http origin.
	prev := via[len(via)-1].URL
	if prev.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect downgrade to %q", req.URL.Scheme)
	}
	if req.URL.Scheme != "https" && req.URL.Scheme != "http" {
		return fmt.Errorf("refusing redirect to scheme %q", req.URL.Scheme)
	}
	return nil
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// fetchOptions controls one upstream fetch.
type fetchOptions struct {
	// cacheable paths (ladder, live) are cached and coalesced.
	cacheable bool
	// notFound reports an upstream 404 as errUpstreamNotFound. Only the
	// bot lookup sets it: a 404 on a fixed list path means the upstream
	// contract broke, which is a 502, not a missing resource.
	notFound bool
	// validate checks the endpoint schema. A cacheable body is cached
	// only after validate succeeds, so a transient malformed response
	// cannot pin a 502 in the cache for the whole TTL.
	validate func([]byte) error
}

// get fetches a fixed API path. Cacheable paths are served from a
// short-lived in-memory cache, and concurrent cache misses for the same
// path are coalesced into a single upstream call, so a burst of readers
// does not hammer the upstream.
func (u *upstream) get(path string, opts fetchOptions) ([]byte, error) {
	if !opts.cacheable {
		return u.fetch(path, opts)
	}

	u.mu.Lock()
	if entry, ok := u.cache[path]; ok && time.Now().Before(entry.expiresAt) {
		body := append([]byte(nil), entry.body...)
		u.mu.Unlock()
		return body, nil
	}
	if call, ok := u.inflight[path]; ok {
		call.waiters++
		u.mu.Unlock()
		<-call.done
		if call.err != nil {
			return nil, call.err
		}
		return append([]byte(nil), call.body...), nil
	}
	call := &inflightCall{done: make(chan struct{})}
	u.inflight[path] = call
	u.mu.Unlock()

	body, err := u.fetch(path, opts)

	u.mu.Lock()
	if err == nil {
		u.cache[path] = cacheEntry{
			body:      append([]byte(nil), body...),
			expiresAt: time.Now().Add(cacheTTL),
		}
	}
	call.body, call.err = body, err
	delete(u.inflight, path)
	close(call.done)
	u.mu.Unlock()

	if err != nil {
		return nil, err
	}
	return append([]byte(nil), body...), nil
}

// fetch performs one upstream request and validates the response. It
// never caches; get owns the cache and only stores bodies fetch accepted.
func (u *upstream) fetch(path string, opts fetchOptions) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, u.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	// The API edge rejects some default library user agents.
	req.Header.Set("User-Agent", "gofiber-recipes-battle-training/1.0")

	resp, err := u.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound && opts.notFound {
		return nil, errUpstreamNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("upstream response exceeded %d bytes", maxResponseBytes)
	}
	if !json.Valid(body) {
		return nil, errors.New("upstream returned invalid JSON")
	}
	if opts.validate != nil {
		if err := opts.validate(body); err != nil {
			return nil, err
		}
	}
	return body, nil
}

type ladderEntry struct {
	Rank   int    `json:"rank"`
	Bot    string `json:"bot"`
	Rating *int64 `json:"rating"`
	Games  int64  `json:"games"`
	Wins   int64  `json:"wins"`
	Losses int64  `json:"losses"`
	Draws  int64  `json:"draws"`
}

type ladderRow struct {
	Rank    int     `json:"rank"`
	Bot     string  `json:"bot"`
	Rating  *int64  `json:"rating"`
	Games   int64   `json:"games"`
	Wins    int64   `json:"wins"`
	Losses  int64   `json:"losses"`
	Draws   int64   `json:"draws"`
	WinRate float64 `json:"win_rate"`
}

// summarizeLadder validates entries field by field, drops malformed or
// duplicate rows, sorts by rank, and returns at most limit rows.
func summarizeLadder(body []byte, limit int) ([]ladderRow, error) {
	// Decode rows independently: one wrong-typed field (e.g.
	// "wins":"7") drops that row instead of rejecting the whole ladder.
	// A missing or null list is still an error; an empty list is fine.
	var payload struct {
		Entries []json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload.Entries == nil {
		return nil, errors.New("ladder payload has no entries list")
	}

	rows := make([]ladderRow, 0, len(payload.Entries))
	seen := make(map[string]bool)
	for _, raw := range payload.Entries {
		var entry ladderEntry
		if err := json.Unmarshal(raw, &entry); err != nil {
			continue
		}
		if !botNamePattern.MatchString(entry.Bot) || seen[entry.Bot] {
			continue
		}
		if entry.Rank < 1 || entry.Games < 0 || entry.Wins < 0 || entry.Losses < 0 || entry.Draws < 0 {
			continue
		}
		if entry.Rating != nil && *entry.Rating < 0 {
			continue
		}
		// Subtraction-based so huge counts cannot overflow the sum and
		// slip past the consistency check.
		if entry.Wins > entry.Games ||
			entry.Losses > entry.Games-entry.Wins ||
			entry.Draws > entry.Games-entry.Wins-entry.Losses {
			continue
		}
		seen[entry.Bot] = true
		winRate := 0.0
		if entry.Games > 0 {
			winRate = float64(entry.Wins) / float64(entry.Games)
		}
		rows = append(rows, ladderRow{
			Rank: entry.Rank, Bot: entry.Bot, Rating: entry.Rating,
			Games: entry.Games, Wins: entry.Wins, Losses: entry.Losses,
			Draws: entry.Draws, WinRate: winRate,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Rank != rows[j].Rank {
			return rows[i].Rank < rows[j].Rank
		}
		return rows[i].Bot < rows[j].Bot
	})
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

type liveMatch struct {
	ID     string `json:"id"`
	Ladder string `json:"ladder"`
	Status string `json:"status"`
	A      struct {
		Bot string `json:"bot"`
	} `json:"a"`
	B struct {
		Bot string `json:"bot"`
	} `json:"b"`
	WatchURL string `json:"watch_url"`
}

type liveRow struct {
	ID       string `json:"id"`
	Ladder   string `json:"ladder"`
	Status   string `json:"status"`
	BotA     string `json:"bot_a"`
	BotB     string `json:"bot_b"`
	WatchURL string `json:"watch_url"`
}

func summarizeLive(body []byte, limit int) ([]liveRow, error) {
	// As with the ladder, decode rows independently so one malformed
	// match cannot reject the whole list; a missing or null list is an
	// error, an empty list is fine.
	var payload struct {
		Live []json.RawMessage `json:"live"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload.Live == nil {
		return nil, errors.New("live payload has no live list")
	}
	rows := make([]liveRow, 0, len(payload.Live))
	seen := make(map[string]bool)
	for _, raw := range payload.Live {
		var match liveMatch
		if err := json.Unmarshal(raw, &match); err != nil {
			continue
		}
		if match.ID == "" || len(match.ID) > 128 || seen[match.ID] ||
			len(match.Ladder) > 64 || len(match.Status) > 64 ||
			!botNamePattern.MatchString(match.A.Bot) ||
			!botNamePattern.MatchString(match.B.Bot) ||
			!validWatchURL(match.WatchURL) {
			continue
		}
		seen[match.ID] = true
		rows = append(rows, liveRow{
			ID: match.ID, Ladder: match.Ladder, Status: match.Status,
			BotA: match.A.Bot, BotB: match.B.Bot, WatchURL: match.WatchURL,
		})
		if len(rows) == limit {
			break
		}
	}
	return rows, nil
}

// validWatchURL accepts an empty watch URL or an absolute http(s) one;
// anything else (javascript:, data:, relative junk) drops the row.
func validWatchURL(raw string) bool {
	if raw == "" {
		return true
	}
	if len(raw) > 2048 {
		return false
	}
	parsed, err := url.Parse(raw)
	return err == nil && parsed.Hostname() != "" &&
		(parsed.Scheme == "https" || parsed.Scheme == "http")
}

// validateBotRecord requires the bot endpoint to return a JSON object,
// not an array, string, or null that would be passed through as-is.
func validateBotRecord(body []byte) error {
	var record map[string]json.RawMessage
	if err := json.Unmarshal(body, &record); err != nil {
		return err
	}
	if len(record) == 0 {
		return errors.New("bot payload is not a non-empty object")
	}
	return nil
}

func parseLimit(c fiber.Ctx) (int, error) {
	if !c.Request().URI().QueryArgs().Has("limit") {
		return defaultLimit, nil
	}
	raw := c.Query("limit")
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > maxLimit {
		return 0, fiber.NewError(fiber.StatusBadRequest,
			fmt.Sprintf("limit must be an integer in [1, %d]", maxLimit))
	}
	return limit, nil
}

func upstreamError(c fiber.Ctx, err error) error {
	if errors.Is(err, errUpstreamNotFound) {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"success": false,
			"error":   "not found on battle.training",
		})
	}
	// Do not leak upstream bodies or transport details to clients.
	log.Printf("battle.training upstream error: %v", err)
	return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{
		"success": false,
		"error":   "battle.training upstream unavailable",
	})
}

func newApp(up *upstream) *fiber.App {
	app := fiber.New()

	app.Get("/", func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"service": "battle-training",
			"routes":  []string{"/ladder?limit=10", "/bots/:name", "/live?limit=10"},
		})
	})

	app.Get("/ladder", func(c fiber.Ctx) error {
		limit, err := parseLimit(c)
		if err != nil {
			return err
		}
		body, err := up.get("/api/ladder", fetchOptions{
			cacheable: true,
			validate: func(body []byte) error {
				_, err := summarizeLadder(body, maxLimit)
				return err
			},
		})
		if err != nil {
			return upstreamError(c, err)
		}
		rows, err := summarizeLadder(body, limit)
		if err != nil {
			return upstreamError(c, err)
		}
		return c.JSON(fiber.Map{"success": true, "entries": rows})
	})

	app.Get("/bots/:name", func(c fiber.Ctx) error {
		name := c.Params("name")
		if !botNamePattern.MatchString(name) {
			return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
				"success": false,
				"error":   "invalid bot name",
			})
		}
		body, err := up.get("/api/bots/"+url.PathEscape(name), fetchOptions{
			notFound: true,
			validate: validateBotRecord,
		})
		if err != nil {
			return upstreamError(c, err)
		}
		// Return the upstream bot record as-is; it is already validated JSON.
		c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		return c.Send(body)
	})

	app.Get("/live", func(c fiber.Ctx) error {
		limit, err := parseLimit(c)
		if err != nil {
			return err
		}
		body, err := up.get("/api/live", fetchOptions{
			cacheable: true,
			validate: func(body []byte) error {
				_, err := summarizeLive(body, maxLimit)
				return err
			},
		})
		if err != nil {
			return upstreamError(c, err)
		}
		rows, err := summarizeLive(body, limit)
		if err != nil {
			return upstreamError(c, err)
		}
		return c.JSON(fiber.Map{"success": true, "live": rows})
	})

	return app
}

func main() {
	baseURL := os.Getenv("BATTLE_TRAINING_API_URL")
	if baseURL == "" {
		baseURL = defaultAPIBase
	}
	up, err := newUpstream(baseURL, nil)
	if err != nil {
		log.Fatal(err)
	}
	log.Fatal(newApp(up).Listen(":3000"))
}
