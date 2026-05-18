# AGENTS.md — yuno-paygate

## Quick start (agent reference)

```bash
make run-all           # both binaries on host (mockpsp background, server foreground)
make docker-up         # full stack in containers (recommended)
make test              # go test -race ./... (always use -race)
```

## Module & deps

- Module: `github.com/alejodeltoro/yuno-paygate`, Go 1.25.0
- One external dep: `golang.org/x/time/rate` — do **not** add others without explicit approval
- Stdlib `net/http` with Go 1.22+ pattern routing (`GET /payments/{id}`, not chi/gorilla/mux)
- No frameworks, no ORMs, no config libraries — env vars only

## Architecture invariants (get these wrong → bugs)

- **Rate limiting at dequeue, not enqueue.** HTTP clients always get `202 Accepted` immediately. The token bucket gates the outflow to the PSP inside the worker goroutines (`internal/queue/worker.go`).
- **Single registry is idempotency + status.** The `map[string]*Record` in `internal/idempotency/registry.go` is the sole source of truth. `InsertIfAbsent` holds a full write lock — the check-and-insert is atomic.
- **`declined` is `StateCompleted`, not `StateFailed`.** Only PSP infrastructure errors (5xx, timeout, circuit-open) map to `StateFailed`.
- **Failed transactions replay the cached failure, not retry.** Same txn_id after failure → `200 + X-Idempotent-Replay: true`. Client must mint a new txn_id to retry.
- **Position formula:** `max(0, job.Seq - dispatchedSeq)`. `dispatchedSeq` is incremented by the worker *before* `limiter.Wait()`, so position 0 includes the brief window between dispatch and token grant.

## Binaries (three separate entrypoints)

| Binary | Package | Role |
|--------|---------|------|
| server | `cmd/server` | Main payment queueing service (:8080) |
| mockpsp | `cmd/mockpsp` | Separate mock PSP server (:9090) |
| loadtest | `cmd/loadtest` | Burst load-test client (one-shot) |

The mock PSP is a standalone binary, not mounted inside the server. This was deliberate (SPEC decision D11). Swap to a real PSP via `PSP_URL` env var.

## Configuration

All via env vars with defaults in `internal/config/config.go`. Key vars:

| Var | Default | Notes |
|-----|---------|-------|
| `RATE_RPS` | 50 | Token bucket rate |
| `WORKER_CONCURRENCY` | 32 | Goroutines draining queue |
| `QUEUE_CAPACITY` | 50000 | Bounded channel → 503 when full |
| `PSP_URL` | `http://localhost:9090/authorize` | Points at mock PSP by default |
| `PSP_TIMEOUT_MS` | 2000 | Per-PSP-call timeout |

When using Docker Compose, `PSP_URL` is hardcoded to `http://mockpsp:9090/authorize` (service-name DNS). Do not change `PORT` or `MOCK_PSP_PORT` in compose — they're fixed by the network topology.

## Testing

```bash
go test -race ./...                    # mandatory — must pass under -race
go test -race -v ./internal/api/...    # includes 6 integration tests (real stack + httptest mock PSP)
go test -race -v ./internal/breaker/...   # clock-injected circuit breaker tests (no real time.Sleep)
```

Integration tests (`internal/api/integration_test.go`) spin up the full stack. They use a mock PSP handler with 10–50ms sleep (not 100–500ms) to keep tests fast.

Circuit breaker tests inject a fake clock via `newWithClock` — do not add `time.Sleep` to breaker tests.

## Docker Compose

```bash
make docker-build       # build all 3 images (<20 MB each)
make docker-up          # start stack (cold ~25s, warm <5s)
make docker-smoke       # curl-based smoke test
make docker-loadtest    # burst load test inside compose network
make docker-down        # clean teardown
```

Images are tagged `yuno-paygate/{server,mockpsp,loadtest}:dev`. The `loadtest` service is behind a `profiles: ["tools"]` — it runs as a one-shot via `docker compose run --rm loadtest`, not with `docker compose up`.

## Repository hygiene

- `.env` and `.env.local` are gitignored. Copy `.env.example` → `.env` to override defaults.
- `bin/`, `loadtest` binary, `*.exe`, `*.test` are gitignored. Do not commit build artifacts.
- `gofmt -w .` before commits. The project uses standard Go formatting.
- The `SPEC.md` is the authoritative requirements document — read it before any major feature work.
- `ARCHITECTURE.md` has the ASCII component diagram and design decision rationale.

## Stretch features (Phase 5)

- `GET /metrics` — JSON snapshot of atomic counters + queue depth + circuit state
- Circuit breaker — `internal/breaker/breaker.go`, hand-rolled, three-state (Closed/Open/HalfOpen). Injected clock for testing. Wired in `internal/queue/worker.go` via `NewWorkerPoolWithBreaker`.
- Priority queueing and explicit concurrency control were **skipped** (low ROI per SPEC D12).

## What looks like a bug but isn't

- The loadtest binary reports "Other" (422 fingerprint conflicts) when duplicates re-randomize `customerID`/`amount` — this is correct behavior, not a bug. Same txn_id + different payload = `idempotency_key_conflict`.
- Processing time < `N / RATE_RPS` on fresh start — the token bucket has `burst=rps`, allowing initial burst drain before steady-state discipline.
