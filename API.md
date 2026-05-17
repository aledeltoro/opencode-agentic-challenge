# API Reference

## Base URL

```
http://localhost:8080
```

All responses carry an `X-Request-ID` header with a UUID v4 identifying the request.

---

## POST /payments

Submit a payment authorization request. The service enqueues the job and returns immediately.

### Request

```http
POST /payments
Content-Type: application/json
```

```json
{
  "transaction_id": "txn_abc123",
  "customer_id":    "cust_456",
  "amount":         150000,
  "currency":       "IDR"
}
```

| Field | Type | Required | Description |
|---|---|---|---|
| `transaction_id` | string | ✓ | Unique idempotency key for this payment attempt |
| `customer_id` | string | ✓ | Identifier of the paying customer |
| `amount` | integer | ✓ | Payment amount in minor currency units (must be > 0) |
| `currency` | string | ✓ | ISO 4217 code — one of `IDR`, `USD`, `SGD` |

### Responses

| Status | Condition | Body |
|---|---|---|
| `202 Accepted` | New request accepted and queued | See below |
| `200 OK` + `X-Idempotent-Replay: true` | Same txn_id + payload already reached terminal state | Terminal body (same shape as `GET /payments/{id}`) |
| `400 Bad Request` | JSON decode error or missing/invalid fields | Error envelope with `details.failing_fields` |
| `409 Conflict` | txn_id is currently queued or being processed | Error envelope with current state + status URL |
| `422 Unprocessable Entity` | Same txn_id with different payload (fingerprint conflict) | Error envelope |
| `503 Service Unavailable` + `Retry-After: 1` | Queue is at capacity | Error envelope with `error: "queue_full"` |

#### 202 — New request accepted

```json
{
  "transaction_id":         "txn_abc123",
  "state":                  "queued",
  "position":               5,
  "estimated_wait_seconds": 0.4,
  "status_url":             "/payments/txn_abc123"
}
```

| Field | Description |
|---|---|
| `position` | Approximate position in the queue (0 = being processed) |
| `estimated_wait_seconds` | Best-effort ETA; not an SLA |
| `status_url` | Relative URL to poll for status |

#### 400 — Validation error

```json
{
  "error":   "validation_error",
  "message": "request validation failed",
  "details": {
    "failing_fields": ["amount", "currency"]
  }
}
```

#### 409 — Duplicate in-flight

```json
{
  "error":   "duplicate_in_flight",
  "message": "transaction is already queued or being processed",
  "details": {
    "transaction_id": "txn_abc123",
    "current_state":  "queued",
    "status_url":     "/payments/txn_abc123"
  }
}
```

#### 422 — Fingerprint conflict

```json
{
  "error":   "idempotency_key_conflict",
  "message": "transaction_id reused with different payload",
  "details": {
    "transaction_id": "txn_abc123"
  }
}
```

#### 503 — Queue full

```json
{
  "error":   "queue_full",
  "message": "service is at capacity, please retry",
  "details": {}
}
```

Response also includes `Retry-After: 1` header.

---

## GET /payments/{transaction_id}

Poll the status of a previously submitted payment.

### Request

```http
GET /payments/txn_abc123
```

### Responses

| Status | Condition |
|---|---|
| `200 OK` | Record found — body shape depends on state (see below) |
| `404 Not Found` | Record does not exist or has expired past TTL |

#### State: queued

```json
{
  "transaction_id":         "txn_abc123",
  "state":                  "queued",
  "position":               3,
  "estimated_wait_seconds": 0.3,
  "enqueued_at":            "2026-05-17T12:34:56Z"
}
```

#### State: processing

```json
{
  "transaction_id": "txn_abc123",
  "state":          "processing",
  "started_at":     "2026-05-17T12:34:57Z"
}
```

#### State: completed (approved)

```json
{
  "transaction_id": "txn_abc123",
  "state":          "completed",
  "result": {
    "status":         "approved",
    "psp_reference":  "psp_9f8e7d6c",
    "decline_reason": null,
    "completed_at":   "2026-05-17T12:35:00Z"
  }
}
```

#### State: completed (declined)

```json
{
  "transaction_id": "txn_abc123",
  "state":          "completed",
  "result": {
    "status":         "declined",
    "psp_reference":  "psp_1a2b3c4d",
    "decline_reason": "insufficient_funds",
    "completed_at":   "2026-05-17T12:35:01Z"
  }
}
```

> Note: `declined` is a **completed** state — the PSP responded successfully but rejected the payment. Only infrastructure errors produce a `failed` state.

#### State: failed

```json
{
  "transaction_id": "txn_abc123",
  "state":          "failed",
  "error": {
    "category": "psp_timeout",
    "message":  "error"
  },
  "failed_at": "2026-05-17T12:35:02Z"
}
```

| `error.category` | Meaning |
|---|---|
| `psp_timeout` | PSP call timed out or context was cancelled |
| `psp_error` | PSP returned HTTP 5xx |
| `psp_rejected` | PSP returned HTTP 4xx |
| `shutdown` | Service shut down while the job was rate-limited |

#### 404 — Not found

```json
{
  "error":   "not_found",
  "message": "transaction not found or has expired",
  "details": {}
}
```

---

## GET /metrics

Returns a point-in-time snapshot of all service counters and state. Useful for operational monitoring and dashboards.

### Request

```http
GET /metrics
```

No query parameters or request body required.

### Response

```http
HTTP/1.1 200 OK
Content-Type: application/json
```

```json
{
  "total_received":        1024,
  "completed":             980,
  "failed":                30,
  "duplicates_in_flight":  5,
  "duplicates_cached":     9,
  "queue_full_rejected":   0,
  "circuit_opens":         1,
  "queue_depth":           14,
  "circuit_breaker_state": "closed",
  "psp_success_rate":      0.9706,
  "avg_wait_ms":           0,
  "uptime_seconds":        3620
}
```

| Field | Type | Description |
|---|---|---|
| `total_received` | integer | Total jobs dequeued and processed by workers since startup |
| `completed` | integer | Jobs that reached `approved` or `declined` (PSP responded successfully) |
| `failed` | integer | Jobs that failed due to infrastructure errors (timeout, psp_error, circuit_open, shutdown) |
| `duplicates_in_flight` | integer | POST /payments requests rejected as `duplicate_in_flight` (409) |
| `duplicates_cached` | integer | POST /payments requests served from idempotency cache (200 replay) |
| `queue_full_rejected` | integer | POST /payments requests rejected because the queue was full (503) |
| `circuit_opens` | integer | Number of times the circuit breaker transitioned to Open state |
| `queue_depth` | integer | Current number of jobs buffered in the queue channel |
| `circuit_breaker_state` | string | Current circuit breaker state: `"closed"`, `"open"`, `"half_open"`, or `"disabled"` |
| `psp_success_rate` | float | `completed / (completed + failed)`. `0` if no jobs have been processed yet |
| `avg_wait_ms` | integer | Reserved for future use; always `0` |
| `uptime_seconds` | integer | Seconds since the server process started |

---

## GET /healthz

Liveness probe. Always returns `200 OK` while the process is running.

### Response

```http
HTTP/1.1 200 OK
Content-Type: application/json
```

```json
{"status": "ok"}
```

---

## GET /readyz

Readiness probe. Returns `200` when the queue has space, `503` when the queue is at or above configured capacity.

### Response — ready

```http
HTTP/1.1 200 OK
Content-Type: application/json
```

```json
{
  "status":      "ready",
  "queue_depth": 142
}
```

### Response — not ready (queue full)

```http
HTTP/1.1 503 Service Unavailable
Content-Type: application/json
```

```json
{
  "status":      "not_ready",
  "reason":      "queue_full",
  "queue_depth": 50000
}
```

---

## Error Envelope

All non-2xx responses (and the `200` replay path) use the canonical error envelope:

```json
{
  "error":   "snake_case_error_code",
  "message": "Human-readable explanation.",
  "details": {}
}
```

`details` is always present as an object (never `null`) so clients can safely access it without nil-checks.

---

## Mock PSP

The mock PSP is a standalone binary at `cmd/mockpsp` that simulates a real PSP.

### Endpoint

```
POST http://localhost:9090/authorize
```

### Request

```json
{
  "transaction_id":     "txn_abc123",
  "amount":             150000,
  "currency":           "IDR",
  "customer_reference": "cust_456"
}
```

### Response — approved (HTTP 200)

```json
{
  "psp_reference":  "psp_9f8e7d6c",
  "status":         "approved",
  "decline_reason": null,
  "processed_at":   "2026-05-17T12:35:00Z"
}
```

### Response — declined (HTTP 200)

```json
{
  "psp_reference":  "psp_1a2b3c4d",
  "status":         "declined",
  "decline_reason": "insufficient_funds",
  "processed_at":   "2026-05-17T12:35:01Z"
}
```

### Response — gateway error (HTTP 502)

```json
{
  "error":   "psp_error",
  "message": "upstream gateway error"
}
```

### Behaviour

- Sleeps 100–500ms per request to simulate network + processing latency.
- Returns HTTP 502 with probability `MOCK_PSP_FAILURE_RATE` (default `0.07` = 7%).
- Returns `declined` with independent 5% probability.
- Otherwise returns `approved`.
