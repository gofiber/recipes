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

	mu    sync.Mutex
	cache map[string]cacheEntry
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
	if parsed.Host == "" || parsed.User != nil {
		return nil, fmt.Errorf("API base URL must have a host and no credentials")
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	return &upstream{
		baseURL: strings.TrimRight(baseURL, "/"),
		client:  client,
		cache:   make(map[string]cacheEntry),
	}, nil
}

// get fetches a fixed API path. Cacheable paths are served from a short-lived
// in-memory cache so a burst of readers does not hammer the upstream.
func (u *upstream) get(path string, cacheable bool) ([]byte, error) {
	if cacheable {
		u.mu.Lock()
		if entry, ok := u.cache[path]; ok && time.Now().Before(entry.expiresAt) {
			body := append([]byte(nil), entry.body...)
			u.mu.Unlock()
			return body, nil
		}
		u.mu.Unlock()
	}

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

	if resp.StatusCode == http.StatusNotFound {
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

	if cacheable {
		u.mu.Lock()
		u.cache[path] = cacheEntry{
			body:      append([]byte(nil), body...),
			expiresAt: time.Now().Add(cacheTTL),
		}
		u.mu.Unlock()
	}
	return body, nil
}

type ladderEntry struct {
	Rank   int    `json:"rank"`
	Bot    string `json:"bot"`
	Rating *int   `json:"rating"`
	Games  int    `json:"games"`
	Wins   int    `json:"wins"`
	Losses int    `json:"losses"`
	Draws  int    `json:"draws"`
}

type ladderRow struct {
	Rank    int     `json:"rank"`
	Bot     string  `json:"bot"`
	Rating  *int    `json:"rating"`
	Games   int     `json:"games"`
	Wins    int     `json:"wins"`
	Losses  int     `json:"losses"`
	Draws   int     `json:"draws"`
	WinRate float64 `json:"win_rate"`
}

// summarizeLadder validates entries field by field, drops malformed or
// duplicate rows, sorts by rank, and returns at most limit rows.
func summarizeLadder(body []byte, limit int) ([]ladderRow, error) {
	var payload struct {
		Entries []ladderEntry `json:"entries"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload.Entries == nil {
		return nil, errors.New("ladder payload has no entries list")
	}

	rows := make([]ladderRow, 0, len(payload.Entries))
	seen := make(map[string]bool)
	for _, entry := range payload.Entries {
		if !botNamePattern.MatchString(entry.Bot) || seen[entry.Bot] {
			continue
		}
		if entry.Rank < 1 || entry.Games < 0 || entry.Wins < 0 || entry.Losses < 0 || entry.Draws < 0 {
			continue
		}
		if entry.Wins+entry.Losses+entry.Draws > entry.Games {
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
	sort.Slice(rows, func(i, j int) bool { return rows[i].Rank < rows[j].Rank })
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
	var payload struct {
		Live []liveMatch `json:"live"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	if payload.Live == nil {
		return nil, errors.New("live payload has no live list")
	}
	rows := make([]liveRow, 0, len(payload.Live))
	for _, match := range payload.Live {
		if match.ID == "" || match.A.Bot == "" || match.B.Bot == "" {
			continue
		}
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
		body, err := up.get("/api/ladder", true)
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
		body, err := up.get("/api/bots/"+url.PathEscape(name), false)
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
		body, err := up.get("/api/live", true)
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
