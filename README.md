# yuno-paygate

Payment queueing and rate-limiting service for high-traffic flash sales.

## Overview

yuno-paygate sits between checkout and your Payment Service Provider (PSP), protecting it from traffic spikes by buffering payment requests in a bounded in-memory queue and draining them at a configurable rate. It provides strong idempotency guarantees (duplicate detection, cached replay) and exposes real-time queue position and ETA to the frontend. Built entirely in Go with a single third-party dependency (`golang.org/x/time/rate`).

## Quick Start

### Prerequisites

- Go 1.25+
- (Optional, for one-command spin-up) Docker 24+ and Docker Compose v2

### Run the full stack with Docker Compose (recommended)

```bash
make docker-build       # build the images (one-time)
make docker-up          # start server + mockpsp in the background
make docker-smoke       # verify with smoke test
make docker-loadtest    # exercise under burst load
make docker-down        # stop everything
```

`server` is reachable at http://localhost:8080, `mockpsp` at http://localhost:9090.

### Run locally (Go toolchain required)

```bash
# Terminal 1 — start mock PSP on :9090
make run-mockpsp

# Terminal 2 — start payment server on :8080
make run
```

### Or run both with one command

```bash
make run-all
```

## Configuration

All configuration is via environment variables with safe defaults.

| Env Var | Default | Description |
|---|---|---|
| `PORT` | `8080` | TCP port the payment server listens on |
| `PSP_URL` | `http://localhost:9090/authorize` | PSP authorization endpoint |
| `RATE_RPS` | `50` | Max requests per second sent to the PSP |
| `WORKER_CONCURRENCY` | `32` | Number of goroutines draining the queue |
| `QUEUE_CAPACITY` | `50000` | Max buffered payment jobs |
| `IDEMPOTENCY_TTL_SECONDS` | `600` | How long completed/failed records are cached for replay |
| `PSP_TIMEOUT_MS` | `2000` | Per-PSP-call HTTP timeout in milliseconds |
| `DRAIN_TIMEOUT_SECONDS` | `10` | Graceful shutdown drain budget |
| `BREAKER_THRESHOLD` | `10` | Consecutive PSP failures before circuit opens |
| `BREAKER_COOLDOWN_SECONDS` | `30` | Time the open circuit waits before half-opening |
| `MOCK_PSP_FAILURE_RATE` | `0.07` | Fraction of mock PSP calls that return HTTP 502 |
| `MOCK_PSP_PORT` | `9090` | Port the mock PSP binary listens on |

When running via `make docker-up`, copy `.env.example` to `.env` to override any of these.

## API Reference

See [API.md](API.md) for full request/response documentation and examples.

### Endpoints at a glance

| Method | Path | Description |
|---|---|---|
| `POST` | `/payments` | Submit a payment authorization request |
| `GET` | `/payments/{id}` | Poll payment status |
| `GET` | `/metrics` | Metrics snapshot (total received, success rate, circuit state, queue depth) |
| `GET` | `/healthz` | Liveness probe — always `200 {"status":"ok"}` |
| `GET` | `/readyz` | Readiness probe — `503` when queue is full |

## Running tests

```bash
make test
# Equivalent to:
go test -race ./...
```

## Running the load test

The load test requires a running server and mock PSP (`make run-all`).

```bash
make loadtest

# Or with custom parameters:
go run ./cmd/loadtest -url http://localhost:8080 -n 500 -dup 0.15 -burst-ms 3000

# Available flags:
#   -url        server base URL (default: http://localhost:8080)
#   -n          total requests to send (default: 200)
#   -dup        fraction that are duplicate txn_ids (default: 0.10)
#   -burst-ms   spread requests over this many ms (default: 5000)
#   -workers    concurrent HTTP workers (default: 20)
```

## Design Decisions

- **Rate limit applied at dequeue, not enqueue** — The service absorbs traffic spikes internally; every HTTP client receives `202 Accepted` immediately. PSP sees a steady stream at `RATE_RPS`.
- **Single in-memory registry for idempotency + status** — A `sync.RWMutex`-protected map is the sole source of truth. `InsertIfAbsent` is atomic: no window between duplicate check and insert, eliminating the double-charge pattern.
- **Buffered channel queue (FIFO) with bounded capacity** — When the channel is full, clients receive `503 Service Unavailable` with a `Retry-After: 1` header. No unbounded memory growth.
- **Failed/timed-out transactions return cached failure on replay** — Re-submitting a failed txn_id returns the cached failure with `X-Idempotent-Replay: true`. Clients must mint a new `transaction_id` to retry, which prevents accidental double charges after PSP timeouts.
- **Separate mock PSP binary with configurable failure rate** — `cmd/mockpsp` is a standalone HTTP server on port 9090 with adjustable latency (100–500ms) and failure rate (`MOCK_PSP_FAILURE_RATE`). Swap for a real PSP by pointing `PSP_URL` at it.

## Known Limitations

- **In-memory only** — Process restart loses the in-flight queue. Future work: persist queue + registry to Redis or Postgres for crash-safety and multi-instance deployments.
- **PSP timeout ambiguity** — When a PSP call times out, the transaction is marked `failed` with category `psp_timeout`. The actual PSP outcome is unknown; clients must reconcile out-of-band (e.g. via PSP dashboard) before retrying with a new `transaction_id`.
- **Single-node rate limiter** — The token bucket lives in-process. Horizontal scaling requires a distributed rate limiter (e.g. Redis-backed sliding window).
