#!/usr/bin/env bash
# smoke.sh — basic end-to-end smoke test against a running server.
# Usage:
#   BASE_URL=http://localhost:8080 ./scripts/smoke.sh
#
# Requires: curl, jq
set -e

BASE_URL="${BASE_URL:-http://localhost:8080}"
echo "=== Smoke test against $BASE_URL ==="

# ── 1. Health check ──────────────────────────────────────────────────────────
echo ""
echo "--- GET /healthz ---"
STATUS=$(curl -s -o /dev/null -w "%{http_code}" "$BASE_URL/healthz")
if [ "$STATUS" != "200" ]; then
  echo "FAIL: /healthz returned $STATUS (expected 200)"
  exit 1
fi
curl -sf "$BASE_URL/healthz" | jq .
echo "PASS: /healthz -> 200"

# ── 2. Submit new payment ────────────────────────────────────────────────────
echo ""
echo "--- POST /payments (new) ---"
# Single request: capture body (-o body_file) AND status code (-w) for the
# same transaction_id so both assertions target the same call.
BODY_FILE=$(mktemp)
HTTP_STATUS=$(curl -s -w "%{http_code}" -o "$BODY_FILE" -X POST "$BASE_URL/payments" \
  -H "Content-Type: application/json" \
  -d '{"transaction_id":"smoke_001","customer_id":"cust_smoke","amount":50000,"currency":"IDR"}')
RESP=$(cat "$BODY_FILE")
rm -f "$BODY_FILE"

echo "$RESP" | jq .
if [ "$HTTP_STATUS" != "202" ] && [ "$HTTP_STATUS" != "200" ]; then
  echo "FAIL: POST /payments returned $HTTP_STATUS (expected 202 or 200)"
  exit 1
fi
echo "PASS: POST /payments -> $HTTP_STATUS"

# ── 3. Poll payment status ───────────────────────────────────────────────────
echo ""
echo "--- GET /payments/smoke_001 ---"
# Extract status_url from response body (present in Phase 2+).
STATUS_URL=$(echo "$RESP" | jq -r '.status_url // empty')
POLL_URL="${STATUS_URL:-/payments/smoke_001}"

STATUS_BODY_FILE=$(mktemp)
POLL_STATUS=$(curl -s -w "%{http_code}" -o "$STATUS_BODY_FILE" "$BASE_URL$POLL_URL")
STATUS_RESP=$(cat "$STATUS_BODY_FILE")
rm -f "$STATUS_BODY_FILE"

echo "$STATUS_RESP" | jq . 2>/dev/null || echo "$STATUS_RESP"

if [ "$POLL_STATUS" != "200" ] && [ "$POLL_STATUS" != "404" ] && [ "$POLL_STATUS" != "501" ]; then
  echo "FAIL: GET $POLL_URL returned $POLL_STATUS (expected 200/404/501)"
  exit 1
fi
echo "PASS: GET $POLL_URL -> $POLL_STATUS"

# ── 4. Duplicate submission (expect 409 in Phase 2+) ─────────────────────────
echo ""
echo "--- POST /payments (duplicate smoke_001, expect 409) ---"
DUP_STATUS=$(curl -s -o /dev/null -w "%{http_code}" -X POST "$BASE_URL/payments" \
  -H "Content-Type: application/json" \
  -d '{"transaction_id":"smoke_001","customer_id":"cust_smoke","amount":50000,"currency":"IDR"}')
echo "HTTP status: $DUP_STATUS"
if [ "$DUP_STATUS" = "409" ]; then
  echo "PASS: duplicate correctly rejected with 409"
elif [ "$DUP_STATUS" = "200" ]; then
  echo "PASS: duplicate returned cached result (200 idempotent replay)"
elif [ "$DUP_STATUS" = "501" ]; then
  echo "INFO: duplicate detection not yet implemented (Phase 1 stub) - skipping assertion"
else
  echo "FAIL: unexpected status $DUP_STATUS for duplicate submission"
  exit 1
fi

echo ""
echo "=== Smoke test passed ==="
