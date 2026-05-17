# Architecture

## Component Diagram (ASCII)

```
                   +--------------- server binary (:8080) --------+
   client POST ──> │ POST /payments handler                        │
                   │   1. DecodeJSON + validate fields             │
                   │   2. Fingerprint(txnID, custID, amt, curr)    │
                   │   3. Registry.InsertIfAbsent (atomic)         │
                   │      ├─ in-flight dup      ──> 409            │
                   │      ├─ cached terminal    ──> 200 + replay   │
                   │      └─ conflict           ──> 422            │
                   │   4. Queue.Enqueue         ──> 503 on full    │
                   │      (Rollback on error)                      │
                   │   5. 202 + position + ETA                     │
                   │                                               │
   client GET ───> │ GET /payments/{id} handler                    │
                   │   Registry.Get(id) + Queue.Position(seq)      │
                   │                                               │
                   │  chan *Job (cap 50,000)                        │
                   │       │                                        │
                   │       ▼                                        │
                   │  WorkerPool  (K=32 goroutines)                 │
                   │    ├─ Dequeue(ctx)                             │
                   │    ├─ Registry.SetProcessing                   │
                   │    ├─ Queue.IncrementDispatched                │
                   │    ├─ Limiter.Wait(ctx)  ← token bucket       │
                   │    ├─ PSPClient.Authorize(ctx, …)              │
                   │    └─ Registry.SetTerminal                     │
                   │                                               │
                   │  TTL Sweeper goroutine (60s interval)          │
                   +-----------------------------------------------+
                                        │
                                        │ HTTP POST /authorize
                                        ▼
                   +---------- mockpsp binary (:9090) ------------+
                   │ POST /authorize                               │
                   │   sleep 100–500ms                            │
                   │   7% → HTTP 502  (psp_error)                 │
                   │   5% → declined                              │
                   │   else → approved                            │
                   +----------------------------------------------+
```

## Key Design Decisions

### Queueing

Implemented as a buffered Go channel (`chan *Job`, capacity 50,000). The channel provides FIFO ordering and thread-safety for free. Jobs carry a monotonically-increasing `Seq` number (via `atomic.Uint64`) that, combined with a separate `dispatchedSeq` counter (incremented by workers just before `limiter.Wait`), yields a lock-free queue position estimate: `position = max(0, seq − dispatchedSeq)`. When the channel is full, `Enqueue` returns `ErrQueueFull` immediately (non-blocking `select default`), triggering a `503 + Retry-After: 1` response and an immediate registry rollback to keep state consistent.

### Rate Limiting

A token-bucket limiter from `golang.org/x/time/rate` is applied **at dequeue time**, not at ingress. This means HTTP clients always get `202 Accepted` instantly regardless of PSP load, and the queue absorbs traffic bursts while workers drain at the configured `RATE_RPS`. Burst capacity equals `ceil(RATE_RPS)` tokens so a single idle interval can immediately serve up to one second's worth of requests.

### Duplicate Detection & Idempotency

A single `Registry` (in-memory `sync.RWMutex` + `map[string]*Record`) is the sole source of truth for both idempotency checks and live transaction state. `InsertIfAbsent` holds the write lock for the entire check-then-insert operation, making it atomic: no goroutine can enqueue two jobs for the same `transaction_id`. A SHA-256 fingerprint over `(txnID, customerID, amount, currency)` detects key-reuse with different payloads (HTTP 422). Terminal records are retained for `IDEMPOTENCY_TTL_SECONDS` (default 600s) to serve cached replays; a background goroutine sweeps expired records every 60 seconds.

### Mock PSP

`cmd/mockpsp` is a standalone binary (separate process, port 9090) that simulates a real PSP with configurable latency (100–500ms) and failure rate (`MOCK_PSP_FAILURE_RATE`, default 7%). Running it as a separate binary rather than embedding it in the server binary enforces a clean architectural boundary — the PSP is an external HTTP service. Swap in a real PSP by pointing `PSP_URL` at it with no code changes.

### Graceful Shutdown

`signal.NotifyContext` cancels a parent context on SIGINT/SIGTERM. The HTTP server drains in-flight requests via `srv.Shutdown(ctx)` (up to `DRAIN_TIMEOUT_SECONDS`). Only after the HTTP layer is quiet does `workerCancel()` propagate to all worker goroutines; any job that holds a rate-limiter token at shutdown time is marked `failed` with `error_category: "shutdown"`. `pool.Wait()` blocks until every goroutine has called `registry.SetTerminal`, ensuring no write races after process exit.

### Circuit Breaker

The service includes a hand-rolled three-state circuit breaker (`internal/breaker`) that wraps every PSP call in the worker loop. It protects the PSP from a flood of requests when it is unhealthy.

**States:**

| State | Behaviour |
|---|---|
| `closed` | Normal operation. All calls pass through. |
| `open` | Tripped state. All calls are short-circuited immediately with `ErrCircuitOpen`. The job is marked failed with `error_category: "circuit_open"` without consuming a PSP connection. |
| `half_open` | Probe state. A single trial call is allowed after the cooldown elapses. A successful probe closes the breaker; a failed probe re-opens it and resets the cooldown timer. |

**Transition rules:**

- `closed → open`: `BreakerThreshold` (default 10) consecutive failures are recorded without any intervening success.
- `open → half_open`: `BreakerCooldownSeconds` (default 30) have elapsed since the breaker last opened.
- `half_open → closed`: the single probe call succeeds.
- `half_open → open`: the single probe call fails (new cooldown starts immediately).

**Configuration** (environment variables):

| Variable | Default | Description |
|---|---|---|
| `BREAKER_THRESHOLD` | `10` | Consecutive failure count that opens the breaker |
| `BREAKER_COOLDOWN_SECONDS` | `30` | Seconds the breaker stays Open before probing |

Every Closed→Open and HalfOpen→Open transition increments the `circuit_opens` counter visible at `GET /metrics`.

### Metrics

A package-level `*metrics.Counters` singleton (`metrics.Global`) accumulates atomic counters throughout the processing pipeline. Workers increment `total_received`, `completed`, and `failed`. The POST /payments handler increments `duplicates_in_flight`, `duplicates_cached`, and `queue_full_rejected`. The `GET /metrics` endpoint calls `metrics.Global.Snapshot(queueDepth, circuitState, startTime)` to produce a JSON-serialisable point-in-time view. All counters are `sync/atomic.Int64` so they are safe for concurrent access with no mutex overhead.

### Error Handling

All non-2xx responses use a canonical JSON envelope `{"error":"code","message":"...","details":{}}`. `details` is always an object (never `null`) for consistent client-side handling. The `Recover` middleware catches any panicking handler, logs the stack trace via `slog`, and writes a `500 internal_error` response without leaking internals.
