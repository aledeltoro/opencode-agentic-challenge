# SPEC.md — Payment Queueing Service (Yuno Engineering Challenge)

## 1. Context

**Challenge:** "The Jakarta Flash Sale Disaster" — TokoBesar's checkout collapsed under flash-sale load (12,000 attempts in 90 s, 68% timeouts, duplicate charges, PSP suspension threatened). 12.12 sale in 3 weeks expects 15,000+ checkouts in 2 minutes.

**Mission:** Build a Go service that sits between checkout and PSP and:
1. Rate-limits requests to the PSP (configurable, default 50 RPS).
2. Detects and handles duplicate transaction submissions.
3. Exposes queue status (position + ETA) to the checkout frontend.

**Time budget:** 90 min core + 20 min docs + 10 min polish.
**Scoring:** Rate-limit 25 / Idempotency 25 / Status 20 / Code 12 / API 8 / Docs+Tests 7 / Stretch 3.

---

## 2. Decisions (locked)

| # | Decision | Rationale |
|---|---|---|
| D1 | **Go** + stdlib `net/http` (1.22 pattern routing) | User constraint; zero framework overhead |
| D2 | Single third-party dep: **`golang.org/x/time/rate`** | Battle-tested token bucket |
| D3 | **In-memory** state (map + RWMutex). No SQLite/Redis. | 2h budget; crash-safety out of scope |
| D4 | **`transaction_id`** is the sole idempotency key | Matches spec; no header overhead |
| D5 | **Buffered channel** as the FIFO queue (capacity 50,000) | FIFO for free; no heap unless priority stretch |
| D6 | **Token bucket** rate limiter, `burst = rate` | Kind to PSP; drains fast on recovery |
| D7 | **Rate limit applied at dequeue**, not enqueue | Service absorbs spikes; clients never see 429 |
| D8 | **K=32 worker goroutines** sharing the limiter | Sized for 100–500 ms PSP latency, not just RPS |
| D9 | **Single registry map** holds both idempotency cache and live status | Single source of truth |
| D10 | **TTL = 10 min** from `completed_at`, swept every 60 s | Matches spec |
| D11 | **Mock PSP = separate binary** at `cmd/mockpsp` | Cleaner external-boundary signal; Makefile absorbs ergonomics cost |
| D12 | **Stretch goals: Analytics + Circuit Breaker only** | Highest ROI; priority + explicit concurrency skipped |
| D13 | **Failed txns return cached failure on replay** | Forces new txn_id for retry → prevents double charges |
| D14 | **Bounded queue → 503 + Retry-After** when full | Honest backpressure, no OOM |
| D15 | **No PSP retries inside client** | Retries would multiply effective RPS; failed = terminal |

---

## 3. Domain Model

### Entities

```go
type State int // Queued | Processing | Completed | Failed

type Record struct {
    TxnID       string
    CustomerID  string
    Amount      int64       // minor units, integer
    Currency    string      // ISO 4217: IDR, USD, SGD
    Fingerprint string      // hash of canonical request body
    State       State
    Seq         uint64      // for position math
    EnqueuedAt  time.Time
    UpdatedAt   time.Time
    Result      *PSPResult  // nil until terminal
}

type PSPResult struct {
    Status        string    // approved | declined | error | timeout
    PSPReference  string
    DeclineReason string    // populated when declined
    ErrorCategory string    // psp_timeout | psp_error | circuit_open
    CompletedAt   time.Time
}
```

### State machine

```
[submit] -> QUEUED --(worker dequeue + token granted)--> PROCESSING
                                                              |
                                            +-----------------+----------------+
                                            v                 v                v
                                       COMPLETED         COMPLETED          FAILED
                                       (approved)        (declined)    (timeout/5xx/breaker)
```

- **`declined` is COMPLETED**, not FAILED. Only PSP infra errors are FAILED.

### Duplicate-submission matrix

| Existing state | Outcome | HTTP |
|---|---|---|
| none | Create + enqueue | **202** |
| QUEUED / PROCESSING | Reject `duplicate_in_flight` | **409** |
| COMPLETED (within TTL) | Return cached result + `X-Idempotent-Replay: true` | **200** |
| FAILED (within TTL) | Return cached failure + `X-Idempotent-Replay: true` (client must mint new txn_id to retry) | **200** |
| Same txn_id, different fingerprint | Reject `idempotency_key_conflict` | **422** |
| Record expired (>TTL) | Treat as new | **202** |

---

## 4. Architecture

```
                   +--------------- server binary ---------------+
   client -POST--> | POST /payments handler                      |
                   |   1. Validate                               |
                   |   2. Fingerprint canonical body             |
                   |   3. Registry.InsertIfAbsent (atomic)       |
                   |      +- in-flight dup -> 409                |
                   |      +- cached terminal -> 200 + replay     |
                   |      +- conflict -> 422                     |
                   |   4. queue.Enqueue -> 503 on full (rollback)|
                   |   5. 202 + position + eta                   |
                   |                                             |
                   | GET /payments/{id} handler                  |
                   |   reads registry + queue.Position(seq)      |
                   |                                             |
                   | chan *Job  ->  K=32 workers                 |
                   |                  +- limiter.Wait()          |
                   |                  +- breaker.Execute(        |
                   |                  |    pspClient.Authorize)  |
                   |                  +- registry.SetTerminal    |
                   |                                             |
                   | TTL sweeper (60s)  Metrics counters (atomic)|
                   +---------------------------------------------+
                                          |
                                          | HTTP POST /authorize
                                          v
                   +---------- mockpsp binary (port 9090) -------+
                   | POST /authorize -> sleep 100-500ms,         |
                   |   5-10% return 5xx                          |
                   +---------------------------------------------+
```

### Concurrency invariants

- Registry insert is atomic under write lock; channel enqueue happens after release. If enqueue fails, rollback delete the record.
- `nextSeq` (atomic, incremented on enqueue) + `dispatchedSeq` (atomic, incremented by worker before `limiter.Wait`) => `position = job.Seq - dispatchedSeq`.
- All counters atomic; registry has its own `RWMutex`; rate limiter is internally safe.

### Graceful shutdown

SIGINT/SIGTERM → `server.Shutdown(ctx)` → drain queue up to 10 s → remaining jobs marked `Failed` reason `shutdown`.

---

## 5. API Contract

### `POST /payments`

**Request**
```json
{
  "transaction_id": "txn_abc123",
  "customer_id": "cust_456",
  "amount": 150000,
  "currency": "IDR"
}
```

Validation: txn_id non-empty; customer_id non-empty; amount > 0; currency in {IDR, USD, SGD}.

**Responses**

| Case | HTTP | Body shape |
|---|---|---|
| New | 202 | `{transaction_id, state:"queued", position, estimated_wait_seconds, status_url}` |
| Cached completed | 200 + `X-Idempotent-Replay: true` | full terminal body |
| Cached failed | 200 + `X-Idempotent-Replay: true` | full terminal body |
| In-flight duplicate | 409 | `{error:"duplicate_in_flight", current_state, status_url}` |
| Fingerprint conflict | 422 | `{error:"idempotency_key_conflict"}` |
| Bad input | 400 | `{error:"validation_error", details}` |
| Queue full | 503 + `Retry-After: 1` | `{error:"queue_full"}` |

### `GET /payments/{transaction_id}`

| State | Body |
|---|---|
| queued | `{transaction_id, state, position, estimated_wait_seconds, enqueued_at}` |
| processing | `{transaction_id, state, started_at}` |
| completed | `{transaction_id, state, result:{status, psp_reference, decline_reason, completed_at}}` |
| failed | `{transaction_id, state, error:{category, message}, failed_at}` |
| missing/expired | 404 `{error:"not_found"}` |

### `GET /metrics` (stretch)

```json
{
  "total_received": 0,
  "completed": 0,
  "failed": 0,
  "duplicates_in_flight": 0,
  "duplicates_cached": 0,
  "queue_full_rejections": 0,
  "queue_depth": 0,
  "circuit_breaker_state": "closed",
  "avg_wait_ms": 0,
  "psp_success_rate": 0.0
}
```

### `GET /healthz` — always 200. `GET /readyz` — 200 if workers up and queue < full.

### Error envelope (canonical)

```json
{
  "error": "snake_case_code",
  "message": "Human-readable explanation.",
  "transaction_id": "txn_abc123",
  "details": {}
}
```

Every response carries `X-Request-ID`.

### Mock PSP (separate binary, port 9090)

`POST http://localhost:9090/authorize`

Response after 100–500 ms sleep:
```json
{
  "psp_reference": "psp_9f8e7d",
  "status": "approved",
  "decline_reason": null,
  "processed_at": "2026-05-17T12:34:56Z"
}
```
5–10% of requests return HTTP 502 to simulate transient failures.

---

## 6. Rate Limit, Position, ETA Formulas

- **Limiter:** `rate.NewLimiter(50, 50)`. Configurable via `RATE_RPS`.
- **Position:** `max(0, job.Seq - dispatchedSeq.Load())`, lock-free.
- **ETA:**
  ```
  eta_seconds = position / rate_rps + 0.3 * (position / worker_concurrency)
  ```
  Documented as best-effort, not SLA.

---

## 7. Project Layout

```
yuno-paygate/
├── go.mod                          // github.com/<user>/yuno-paygate
├── go.sum
├── Makefile                        // run, run-mockpsp, run-all, test, loadtest, build
├── README.md
├── ARCHITECTURE.md
├── API.md
├── cmd/
│   ├── server/main.go              // ~80 LOC wiring
│   ├── mockpsp/main.go             // standalone mock PSP server (port 9090)
│   └── loadtest/main.go            // burst client (~120 LOC)
├── internal/
│   ├── api/
│   │   ├── handlers.go
│   │   ├── middleware.go           // requestID, recover, slog access log
│   │   ├── json.go                 // decode/encode + error envelope
│   │   └── handlers_test.go
│   ├── config/config.go            // env loader + defaults
│   ├── queue/
│   │   ├── queue.go                // channel + Seq atomics + Position
│   │   ├── worker.go               // K workers, rate-wait, breaker.Execute
│   │   └── queue_test.go
│   ├── ratelimit/limiter.go        // wrapper over x/time/rate
│   ├── idempotency/
│   │   ├── registry.go             // map + RWMutex + TTL sweep + fingerprint check
│   │   └── registry_test.go
│   ├── psp/client.go               // http.Client, 2s timeout
│   ├── breaker/breaker.go          // hand-rolled circuit breaker (stretch)
│   └── metrics/metrics.go          // atomic counters (stretch)
└── scripts/
    └── smoke.sh                    // curl smoke test
```

### Configuration (env vars, all with defaults)

| Var | Default | Meaning |
|---|---|---|
| `PORT` | `8080` | Server port |
| `PSP_URL` | `http://localhost:9090/authorize` | Mock PSP endpoint |
| `RATE_RPS` | `50` | PSP rate limit |
| `WORKER_CONCURRENCY` | `32` | Worker goroutines |
| `QUEUE_CAPACITY` | `50000` | Max queued jobs |
| `IDEMPOTENCY_TTL_SECONDS` | `600` | Replay window |
| `PSP_TIMEOUT_MS` | `2000` | Per-PSP-call timeout |
| `DRAIN_TIMEOUT_SECONDS` | `10` | Shutdown drain budget |
| `BREAKER_THRESHOLD` | `10` | Consecutive failures to open |
| `BREAKER_COOLDOWN_SECONDS` | `30` | Open -> half-open delay |
| `MOCK_PSP_FAILURE_RATE` | `0.07` | Mock PSP 5xx rate |

---

## 8. Implementation Order (time-boxed)

### Phase 1 — Skeleton (0:00 → 0:15)

1. `go mod init`, `Makefile` targets (`run`, `run-mockpsp`, `run-all`, `test`, `loadtest`).
2. `cmd/server/main.go`: ServeMux, `/healthz`, graceful shutdown via `signal.NotifyContext`.
3. `cmd/mockpsp/main.go`: separate binary on port 9090, sleep + random 502.
4. `internal/config/config.go`: env loader.
5. `internal/api/middleware.go` + `json.go`: requestID, recover, slog, error envelope.

### Phase 2 — Core (0:15 → 0:50) — **70 pts unlocked here**

6. `internal/idempotency/registry.go`: `Get`, `InsertIfAbsent`, `SetState`, `SetTerminal`, `Delete`, fingerprint compare.
7. `internal/queue/queue.go`: channel + `nextSeq`/`dispatchedSeq` atomics + `Position` + `Depth` + `ErrQueueFull`.
8. `internal/ratelimit/limiter.go`: thin wrapper over `rate.Limiter`.
9. `internal/psp/client.go`: `http.Client` with 2 s timeout, `Authorize` method.
10. `internal/queue/worker.go`: K workers — `Dequeue → SetState(Processing) → dispatchedSeq++ → limiter.Wait → Authorize → SetTerminal`.
11. `internal/api/handlers.go`: `POST /payments` (validate → fingerprint → atomic insert → enqueue → 202/200/409/422/503) and `GET /payments/{id}`.
12. Wire everything in `main.go`. Smoke test with curl + mockpsp binary.

### Phase 3 — Polish (0:50 → 1:25) — **20 pts**

13. TTL eviction goroutine in `idempotency`.
14. `GET /readyz`.
15. Verify all error responses use canonical envelope.
16. `go vet`, `gofmt`, `go test -race ./...` clean.

### Phase 4 — Tests & Docs (1:25 → 1:55) — **7 pts**

17. Unit tests: queue FIFO + position; idempotency in-flight/cached/TTL/fingerprint-conflict; rate limiter timing tolerance.
18. Integration test: spin up server + mockpsp via `httptest`, fire 200 reqs, assert elapsed >= `(200-burst)/rps`, poll until terminal, resubmit 20 for cached replay.
19. `cmd/loadtest/main.go`: flags `-url -n -dup -burst-ms`, output achieved RPS, p50/p95 enqueue latency, p50/p95 end-to-end, counts (completed/failed/409/200-replay/503).
20. `README.md` (overview, `make run-all` + `make loadtest`, config table, 3-bullet design decisions), `API.md` (per-endpoint examples), `ARCHITECTURE.md` (diagram + key decisions).

### Phase 5 — Stretch (1:55 → 2:00+) — **3 pts**

21. **Analytics** (~10 min): `internal/metrics/metrics.go` with atomic counters, `GET /metrics` JSON snapshot.
22. **Circuit Breaker** (~15 min): `internal/breaker/breaker.go` hand-rolled (Closed/Open/HalfOpen), wrap PSP call in worker; jobs short-circuit with `error_category="circuit_open"` without consuming a rate-limit token.
23. **Skip:** priority queueing, explicit concurrency-control stretch (K workers already provides this; document in README).

### Triage rules

- At 1:00 with Phase 2 incomplete → finish core minimally, skip `/readyz` and TTL sweep (lazy expire on read), one integration test only.
- At 1:30 with no tests → write **one** end-to-end test that proves rate-limit + idempotency. Skip unit tests.
- At 1:45 green → docs polish over stretch.
- **Never sacrifice:** atomic insert+enqueue correctness, position/ETA on queued status, the loadtest binary.

---

## 9. Definition of Done (review checklist)

A reviewer running `make run-all` then `make loadtest` should observe:

- 200 requests accepted in <1 s at the HTTP layer; processing spans ~`200/50 = 4 s` (rate limiter visible).
- ~5–10% reported as failed (matches mock PSP).
- Duplicate burst (same txn_id ×5) → 1 × 202 + 4 × (409 or 200-replay).
- `GET /payments/{id}` mid-burst shows queued state with monotonically decreasing position.
- All endpoints return canonical JSON error envelope on failure.
- `go test -race ./...` clean.
- README sufficient to run blind in <2 min.

---

## 10. Open risks documented (not blockers)

- **Crash safety:** queue and registry are in-memory; process death loses in-flight work. Documented as future work (Redis/Postgres-backed registry).
- **PSP timeout ambiguity:** mock PSP has no lookup endpoint; timeouts marked `failed` and client must reconcile out-of-band. Documented.
- **Position estimate drift** under heavy burst is cosmetic — documented as best-effort.
