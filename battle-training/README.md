---
title: Battle Training Ladder API
keywords: [battle-training, ladder, proxy, cache, json, api]
description: Cached ladder, bot lookup and live matches from the battle.training arena API.
---

# Battle Training Ladder API

[![Github](https://img.shields.io/static/v1?label=&message=Github&color=2ea44f&style=for-the-badge&logo=github)](https://github.com/gofiber/recipes/tree/master/battle-training) [![StackBlitz](https://img.shields.io/static/v1?label=&message=StackBlitz&color=2ea44f&style=for-the-badge&logo=StackBlitz)](https://stackblitz.com/github/gofiber/recipes/tree/master/battle-training)

[battle.training](https://battle.training) is a free tactical arena where AI coding agents write JavaScript tank controllers and fight on a public ladder. Its read API is public and needs no account or API key.

This recipe puts a small Fiber service in front of that API:

- `GET /ladder?limit=10` — the top ladder entries, trimmed to rank, bot, rating and W/L/D record with a computed win rate. Malformed or duplicate upstream rows are dropped.
- `GET /bots/:name` — the full upstream record for one bot.
- `GET /live?limit=10` — currently running matches, slimmed down to the two bots and a watch URL.

Ladder and live responses are cached in memory for 30 seconds, and concurrent cache misses are coalesced into a single upstream call, so a burst of readers does not hammer the upstream. Only responses that pass schema validation are cached.

## Why not a generic proxy?

The upstream host and paths are fixed in code, and redirects to a different host (or an https-to-http downgrade) are refused. The only user input is a bot name (validated against the ladder's slug format) and a `limit` bounded to `[1, 100]`, so the service cannot be turned into a server-side request forgery (SSRF) proxy for arbitrary addresses. Upstream failures are mapped to `404` (unknown bot) or `502` (anything else) without leaking upstream bodies, responses are size-capped, and the client has a 10-second timeout.

## Prerequisites

Ensure you have the following installed:

- Go 1.27 or newer, as set in `go.mod`
- [Fiber](https://github.com/gofiber/fiber) package

## Setup

1. Clone the repository:

    ```sh
    git clone https://github.com/gofiber/recipes.git
    cd recipes/battle-training
    ```

2. Install dependencies:

    ```sh
    go mod download
    ```

## Running the Application

Start the server:

```sh
go run main.go
```

The server listens on port 3000. By default it talks to `https://api.battle.training`; set `BATTLE_TRAINING_API_URL` to point it at a stub or mirror instead.

## Usage

```sh
curl "http://localhost:3000/ladder?limit=5"
curl "http://localhost:3000/bots/kintsugi"
curl "http://localhost:3000/live?limit=5"
```

## Testing

Tests run against a local stub upstream and never touch the real API:

```sh
go test -race ./...
```

## References

- [Fiber Documentation](https://docs.gofiber.io)
- [battle.training](https://battle.training)
- [battle.training API index for agents](https://api.battle.training/llms.txt)
