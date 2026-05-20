# yuno-paygate — Technical Interview Study Guide

## 1. The Scenario (Why This Exists)

**TokoBesar's "11.11 Mega Sale" disaster:**
- 12,000 checkout attempts in 90 seconds (~133 RPS)
- PSP could only handle 50 RPS reliably
- 68% of requests timed out
- Customers double-charged (repeated "Pay Now" clicks on hung UI)
- ₹847M GMV lost
- PSP threatened account suspension

**The mission:** Build a service that sits between checkout and PSP to absorb spikes, rate-limit outflow, prevent duplicate charges, and give clients queue visibility.

---

## 2. Reading Order (Study the Codebase)

| Order | File | What to Learn |
|---|---|---|
| 1 | `SPEC.md` | Full requirements, locked decisions (D1–D15), API contract, DoD |
| 2 | `ARCHITECTURE.md` | Component diagram, design rationale for every subsystem |
| 3 | `cmd/server/main.go` | How everything wires together (100 LOC, read it all) |
| 4 | `internal/idempotency/registry.go` | The heart — atomic insert, state machine, TTL, sweep (256 LOC) |
| 5 | `internal/queue/queue.go` | Channel FIFO, atomic seq/position math (103 LOC) |
| 6 | `internal/queue/worker.go` | Worker loop, breaker integration, metrics wiring (191 LOC) |
| 7 | `internal/breaker/breaker.go` | Hand-rolled 3-state circuit breaker with clock injection (151 LOC) |
| 8 | `internal/api/handlers.go` | HTTP handlers, validation, idempotency dispatch, replay logic (295 LOC) |
| 9 | `internal/psp/client.go` | HTTP client with error categorization, no retries (117 LOC) |
| 10 | `internal/api/integration_test.go` | Full end-to-end tests with real stack + httptest PSP (454 LOC) |
| 11 | `cmd/mockpsp/main.go` | Standalone mock PSP with latency + failure simulation |
| 12 | `internal/ratelimit/limiter.go` | Token bucket wrapper (47 LOC) |
| 13 | `internal/metrics/metrics.go` | Atomic counters + snapshot (66 LOC) |
| 14 | `cmd/loadtest/main.go` | Burst load test client (~390 LOC) |
| 15 | `internal/api/middleware.go` | RequestID, Recover, AccessLog (114 LOC) |

---

## 3. End-to-End Data Flow

```
Client POST /payments {txn_id, cust_id, amount, currency}
  │
  ├─ [HTTP middleware] RequestID → AccessLog → Recover
  │
  ├─ [Handler] DecodeJSON → validate fields → Fingerprint(body)
  │
  ├─ [Registry.InsertIfAbsent] atomic check:
  │   ├─ Expired terminal? → delete, insert new
  │   ├─ Live + different fingerprint? → 422 idempotency_key_conflict
  │   ├─ Live + same fingerprint + terminal? → 200 + X-Idempotent-Replay: true
  │   ├─ Live + same fingerprint + Queued/Processing? → 409 duplicate_in_flight
  │   └─ None of the above → InsertOK
  │
  ├─ [Queue.Enqueue] non-blocking → assigns monotonic Seq → returns Job
  │   └─ Full? → Registry.Rollback + 503 queue_full + Retry-After: 1
  │
  ├─ [Registry.UpdateSeq] set record.Seq for position queries
  │
  └─ [Response] 202 {transaction_id, state:"queued", position, estimated_wait_seconds, status_url}
```

**Behind the scenes — Worker goroutines (K=32):**

```
for each worker:
  job = Queue.Dequeue(ctx)                ← blocks
  metrics.Global.TotalReceived++
  Queue.IncrementDispatched()             ← position math
  Registry.SetProcessing(job.TxnID)
  Limiter.Wait(ctx)                       ← token bucket gate
  AuthRequest = {txn_id, amount, currency, cust_id from registry}
  
  if breaker != nil:
    breaker.Execute(func() { resp, err = PSPClient.Authorize(ctx, authReq) })
    if ErrCircuitOpen → SetTerminal("error", "circuit_open"), Continue
  else:
    resp, err = PSPClient.Authorize(ctx, authReq)
  
  result = buildPSPResult(resp, err)
  Registry.SetTerminal(job.TxnID, result)
  metrics.Global.Completed++ or metrics.Global.Failed++
```

---

## 4. Deep Dive: Architecture Decisions (Know These Cold)

### 4.1 Rate Limiting at Dequeue, Not Enqueue

**The decision (D7):** The token bucket gates outflow inside the worker goroutines, NOT at the HTTP handler level.

**Why:**
- HTTP clients always get `202 Accepted` immediately — the service absorbs traffic spikes
- Clients never see `429 Too Many Requests` — that would defeat the purpose of the queueing layer
- The PSP sees a steady stream at exactly `RATE_RPS` (default 50)

**Code trace:**
- `limiter.Wait(ctx)` at `worker.go:100` — inside the worker
- `POST /payments` handler at `handlers.go:95-192` — never calls Wait, enqueues and returns

**Interview question: What happens if 10,000 requests arrive in 1 second?**
- All 10,000 get `202 Accepted` within <1s (provided queue capacity allows)
- `Queue.Enqueue` is non-blocking — `select { case ch <- job: ... default: return ErrQueueFull }` (`queue.go:52-57`)
- If queue fills (cap 50,000), remaining get `503 + Retry-After: 1`
- Workers drain at 50 RPS → full queue drains in ~17 minutes
- This is *by design* — the alternative (rejecting at ingress) loses revenue

### 4.2 Single Registry Map = Idempotency + Status

**The decision (D9):** One `map[string]*Record` under `sync.RWMutex` is the sole source of truth for both duplicate detection AND transaction state.

**Why this matters:**
- No separate "in-flight set" and "completed cache" — eliminates a class of consistency bugs
- `InsertIfAbsent` holds the **full write lock** — the check-and-insert is atomic
- No window exists where two goroutines could both see "no record exists" and enqueue the same txn_id

**Code trace:** `registry.go:122-149` — full lock held for the entire check-then-insert:
```go
r.mu.Lock()
defer r.mu.Unlock()
// ... all checks under one lock ...
r.records[rec.TxnID] = rec
return InsertOK, nil
```

**Interview question: Why is RWMutex + map enough? Why not a database unique constraint?**
- 2-hour time budget constraint (SPEC D3)
- Single process — no distributed contention
- The critical section (check + insert) is microseconds
- A DB would add: setup time, driver dependency, connection pool management, cleanup — for zero evaluation points
- For production: yes, persist to Redis or Postgres (documented in README's Known Limitations)

### 4.3 declined = StateCompleted, Not StateFailed

**The decision:** PSP `declined` responses (e.g., insufficient funds) are valid business outcomes, not system failures.

**Code trace:** `registry.go:185-193`:
```go
if result.Status == "approved" || result.Status == "declined" {
    rec.State = StateCompleted
} else {
    rec.State = StateFailed
}
```

Only infrastructure errors set `StateFailed`:
- `psp_timeout` — no response in 2s
- `psp_error` — PSP returned 5xx
- `circuit_open` — breaker tripped
- `shutdown` — worker cancelled during limiter.Wait

**Interview question: Why does this distinction matter?**
- **Cached replay semantics:** both completed and failed records are cached for TTL (10 min)
- If we treated `declined` as `failed`, clients could retry with the same txn_id after TTL expires → bank gets auth request twice → double-charge risk
- By making `declined` terminal/cached, we force the client to mint a new txn_id for any retry — safe

### 4.4 Failed Transactions Replay Cached Failure

**The decision (D13):** Same txn_id after failure → `200 + X-Idempotent-Replay: true` with the original failure body.

**Why this is correct (and the original TokoBesar bug):**
- A PSP timeout is *ambiguous* — we don't know if the bank processed the payment
- Auto-retrying a timed-out txn_id could double-charge the customer
- Instead, we return the cached failure and force the client to use a new txn_id

**Code trace:** `handlers.go:152-156`:
```go
case idempotency.InsertCachedTerminal:
    metrics.Global.DuplicatesCached.Add(1)
    w.Header().Set("X-Idempotent-Replay", "true")
    writeTerminalResponse(w, cfg, existing, q)
    return
```

Note: `InsertCachedTerminal` covers both `StateCompleted` AND `StateFailed` — the `InsertIfAbsent` check at `registry.go:135-137` uses `isTerminal(existing.State)` which is `s == StateCompleted || s == StateFailed`.

### 4.5 Position Formula: max(0, seq - dispatchedSeq)

**The formula (SPEC §6):** `position = max(0, job.Seq - dispatchedSeq.Load())`

**Subtlety:** `dispatchedSeq` is incremented by the worker *before* `limiter.Wait()` — so position 0 includes the brief window between dispatch and actual token grant. This is intentional: it tells the client "you're being processed right now" rather than "you're still queued" while a worker holds you but hasn't gotten a token yet.

**Code trace:** `worker.go:96-100`:
```go
p.queue.IncrementDispatched()    // ← dispatchedSeq++ first
p.registry.SetProcessing(...)    // ← then mark processing
if err := p.limiter.Wait(ctx); err != nil { ... }
```

**Interview question: What's lock-free about this?**
- `nextSeq` and `dispatchedSeq` are both `atomic.Uint64` — no mutex needed for position queries
- `GET /payments/{id}` reads `Position()` on the hot path without acquiring any lock
- Only the registry read in `Get(txnID)` uses `RWMutex.RLock`, but that's a fast map lookup

---

## 5. Concurrency Model

| Component | Synchronization | Why |
|---|---|---|
| Registry (map) | `sync.RWMutex` | Full write lock on InsertIfAbsent (atomic check-and-insert). Read lock on Get/Len. |
| Queue (channel) | Channel is its own sync | FIFO guaranteed by buffered channel semantics. Non-blocking enqueue via `select default`. |
| Seq counters | `atomic.Uint64` | Lock-free position math on the hot path (GET /payments/{id}) |
| Rate limiter | Thread-safe (x/time/rate) | Token bucket internally guarded |
| Circuit breaker | `sync.Mutex` (hand-rolled) | Execute holds lock only for state transitions, releases during fn() call |
| Metrics counters | `atomic.Int64` | Package-level `Global` singleton, safe for concurrent use |
| Mock PSP RNG | `sync.Mutex` (safeRand) | `rand.Rand` is NOT goroutine-safe; manual mutex wrapper |

**Key insight:** The unlock-before-fn pattern in the breaker (`breaker.go:108-109`):
```go
b.mu.Unlock()
err := fn()        // PSP call happens OUTSIDE the lock
b.mu.Lock()        // state transition happens back inside
```
This prevents the breaker lock from being held during a multi-second PSP call — critical for throughput.

---

## 6. Graceful Shutdown Sequence

The order matters (from `cmd/server/main.go:84-100`):

```
1. signal.NotifyContext cancels on SIGINT/SIGTERM
2. srv.Shutdown(shutdownCtx)          ← stop accepting new HTTP connections, drain inflight HTTP
3. workerCancel()                     ← propagate cancellation to all worker goroutines
4. pool.Wait()                        ← block until every worker has called SetTerminal
5. slog.Info("all workers drained")
6. process exits
```

**Why workerCancel after server shutdown:** Workers may hold HTTP server connections — shutting down the server first lets those close cleanly. Workers blocked in `limiter.Wait(ctx)` wake up when ctx is cancelled and mark their jobs as `failed` with `error_category: "shutdown"`.

---

## 7. Circuit Breaker Deep Dive

**States and transitions (`breaker.go:92-137`):**

```
          ┌──────────────────────────────────────────────────┐
          │                                                  │
          ▼                                                  │
     ┌─────────┐  threshold failures    ┌─────────┐         │
     │ CLOSED  │ ──────────────────────→│  OPEN   │         │
     │         │                        │         │         │
     └────┬────┘                        └────┬────┘         │
          │ success                           │ cooldown     │
          │                                   │ elapsed      │
          │                              ┌────▼────┐         │
          └──────────────────────────────│HALF-OPEN│         │
              probe succeeds             │         │         │
                                         └────┬────┘         │
                                              │              │
                                              │ probe fails  │
                                              └──────────────┘
```

**Clock injection for testing (`breaker.go:58, 67-75`):**
```go
type Breaker struct {
    now func() time.Time   // injected clock — defaults to time.Now
}
```
Tests set `now` to a fake clock and advance it by `b.openedAt.Add(time.Hour)`. No `time.Sleep` in any breaker test.

**Why hand-rolled instead of a library?**
- Only ~150 LOC — trivial to understand and audit
- Clock injection for fast, deterministic tests
- No new dependency for 3 stretch points (SPEC D12)

---

## 8. Integration Testing Strategy

**`internal/api/integration_test.go`** — 6 tests, full real stack:
1. `TestIntegration_SubmitAndComplete` — 10 payments all reach terminal
2. `TestIntegration_RateLimiting` — 25 requests at 10 RPS, assert elapsed ≥ 1.5s
3. `TestIntegration_IdempotencyInFlight` — duplicate before completion → 409
4. `TestIntegration_IdempotencyReplay` — duplicate after terminal → 200 replay
5. `TestIntegration_QueueFull` — capacity=1 queue, assert ≥1 503
6. `TestIntegration_ReadyzAndHealthz` — probe endpoints

**Mock PSP in tests:**
- Uses `httptest.Server` — no real network
- Sleeps 10–50ms (not 100–500ms) to keep tests fast
- Same 7% failure rate and 5% decline rate as production mock PSP

---

## 9. Potential Interview Questions

### Technical Design

**Q: "If you had to scale this to handle 100,000 concurrent requests, what would you change?"**
- The in-memory queue is the bottleneck — persist to Redis streams or Kafka
- The single-process token bucket can't span instances — use Redis-backed sliding window or a distributed rate limiter
- The in-memory registry would need to be backed by a database (Postgres unique constraint on txn_id) or a distributed cache (Redis with AOF)
- The loadtest binary could be adapted to run against a multi-instance deployment
- Graceful shutdown would need coordination across instances

**Q: "How would you add priority queueing for VIP customers?"**
- Current: buffered channel (FIFO only)
- Replace `chan *Job` with `container/heap` behind the `Queue` interface
- Two-tier heap: VIP queue + regular queue, weighted draining (e.g., 4:1 ratio)
- Must protect against VIP starvation of regular customers with aging
- This was explicitly skipped (SPEC D12 — "low ROI")

**Q: "What happens if the mock PSP returns 502 for every request?"**
- Worker: `breaker.Execute` sees consecutive failures
- After `BreakerThreshold` (10) failures → breaker trips to Open
- Subsequent dequeues: worker marks jobs `failed` with `error_category="circuit_open"` without calling PSP
- After `BreakerCooldownSeconds` (30s) → breaker probes HalfOpen
- If PSP still down → re-opens immediately
- All this is visible via `GET /metrics` → `circuit_breaker_state: "open"`

**Q: "Why not use a message broker like RabbitMQ or Kafka for the queue?"**
- Technical constraint from challenge: "MUST implement queueing logic ourselves, NOT rely on a message broker's built-in queueing" (SPEC §4 Technical Constraints)
- For a production system, Kafka would be the right choice (durability, multi-consumer, replay)
- But the 2-hour budget and "runnable locally with simple setup" constraint ruled it out

### Go-Specific

**Q: "Why buffered channel instead of a slice + condition variable?"**
- Channel gives FIFO and thread-safety for free — no separate mutex needed
- `select` provides non-blocking enqueue (`select { case ch <- job: ... default: return ErrQueueFull }`)
- `ctx.Done()` cancellation on dequeue is idiomatic Go
- A slice + `sync.Cond` would be ~50 more lines for the same behavior

**Q: "Explain the unlock-before-fn pattern in the circuit breaker."**
- `breaker.go:108-109`: release mutex before calling `fn()` (the PSP call)
- `breaker.go:109`: re-acquire mutex after `fn()` returns for state transition
- This prevents the breaker lock from being held during a potentially multi-second PSP call, which would serialize all worker goroutines on the lock
- Same pattern used for Closed state at lines 122-123

**Q: "Why `atomic.Uint64` and not `sync.Mutex` for seq counters?"**
- Position queries (`GET /payments/{id}`) are on the hot read path — no lock acquisition needed
- `atomic.Load` is a single CPU instruction (on most architectures)
- The counters are independently incremented (enqueue/worker) — no multi-field consistency needed

### Payments Domain

**Q: "What's the difference between authorization and capture?"**
- Authorization: bank verifies funds exist, places a temporary hold — no money moves
- Capture: merchant actually takes the money (can happen hours/days later)
- This service only handles authorization (the challenge scope)
- This is why double-charges from retries are so dangerous — the bank already approved and placed a hold; a second auth is a separate hold

**Q: "Why is a PSP timeout treated as terminal failure rather than retried?"**
- Timeout ambiguity: we sent the request but never got a response. The bank may or may not have processed it.
- Auto-retrying could double-charge (bank processed first attempt, second attempt is a new charge)
- The safest behavior: mark `failed`, cache the result, force client to use new txn_id for retry
- This is exactly the behavior that would have prevented TokoBesar's original double-charge disaster

---

## 10. Key Numbers to Memorize

| Metric | Value | Why |
|---|---|---|
| Default RPS | 50 | Configurable via `RATE_RPS` |
| Worker concurrency | 32 | Sized for 100–500ms PSP latency |
| Queue capacity | 50,000 | 503 when full |
| Idempotency TTL | 600s (10 min) | Cached replay window |
| PSP timeout | 2000ms | Per-PSP-call deadline |
| Breaker threshold | 10 consecutive failures | Trips to Open |
| Breaker cooldown | 30s | Open → HalfOpen delay |
| Mock PSP failure rate | 7% | Configurable via `MOCK_PSP_FAILURE_RATE` |
| Mock PSP decline rate | 5% | Independent of failure rate |
| Graceful drain timeout | 10s | Shutdown budget |
| Image size (Docker) | <20 MB per image | Fully static, stripped binaries |

---

## 11. One-Sentence Summaries for Each Component

| Component | One-liner |
|---|---|
| Registry | Atomic insert-if-absent under full write lock — single source of truth for idempotency and state |
| Queue | Buffered channel with lock-free atomic position = max(0, seq - dispatchedSeq) |
| Limiter | Token bucket from `golang.org/x/time/rate`, applied at dequeue not enqueue |
| PSP Client | HTTP client with error categorization (timeout/5xx/4xx), NO retries |
| Worker Pool | K goroutines: dequeue → increment dispatched → set processing → rate-wait → PSP call → set terminal → metrics |
| Circuit Breaker | Hand-rolled 3-state: Closed→Open after N failures, Open→HalfOpen after cooldown, HalfOpen→Closed on success |
| Metrics | Package-level `atomic.Int64` counters, JSON snapshot via `GET /metrics` |
| Handlers | Thin: validate → InsertIfAbsent → enqueue/rollback → 202/200/409/422/503 |
| Mock PSP | Standalone binary, 100-500ms sleep, 7% 502, 5% declined, concurrent-safe RNG |
| Loadtest | Burst client with percentile reporting, E2E polling, concurrent workers |

---

## 12. "What if" Scenarios to Think Through

1. **What if the queue channel panics during close?** → `Close()` uses `CompareAndSwap` — only one caller closes. `Dequeue` returns `ErrQueueClosed` after drain.

2. **What if the PSP returns `429 Too Many Requests`?** → The PSP client classifies it as `psp_rejected` (4xx). Worker marks Failed. This is a bug in our limiter — PSP should never see > `RATE_RPS`.

3. **What if `InsertIfAbsent` returns `InsertOK` but `Queue.Enqueue` fails?** → Handler calls `Registry.Rollback(txnID)` at `handlers.go:171`. Atomic delete under write lock. No dangling record.

4. **What if two workers pick up jobs with the same txn_id?** → Impossible. The `InsertIfAbsent` lock prevents duplicate enqueue. The channel is FIFO. Only one goroutine dequeues each job.

5. **What if the TTL sweep goroutine panics?** → Currently, the sweep goroutine has no recovery. In production, wrap in `defer recover()`. For this codebase, it's a minor risk — the sweep runs every 60s on a map iteration.
