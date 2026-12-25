# Tomato Live

Backend service for the Tomato Live engineering evaluation: idempotent order creation, transactional order lifecycle management, HMAC-signed payment webhooks, concurrency-safe asynchronous rider dispatch with offer expiry and capacity reservation, live Server-Sent Events (SSE) tracking with straight-line Haversine ETA, grounded AI order support with deterministic fallback, and embedded OpenAPI documentation at `/docs`.

## Architecture Summary

Tomato Live runs as **one long-lived Go process** (HTTP server + background dispatch worker goroutine + in-memory SSE pub/sub hub) backed by a **hosted PostgreSQL database**. There is no Redis, Kafka, or local database service required. See [ARCHITECTURE.md](ARCHITECTURE.md) for the architecture diagram, data model, order lifecycle, dispatch sequence, lock ordering, and trade-offs.

## Prerequisites

- Go (matching `go.mod`)
- Hosted or reachable PostgreSQL database (`DATABASE_URL`)
- Separate disposable PostgreSQL database (`TEST_DATABASE_URL`) for database integration tests and the scale simulation
- Optional: Google Gemini API key (`AI_API_KEY`) for LLM-phrased support replies (endpoint falls back deterministically when omitted)

## Environment Variables

Copy `.env.example` to `.env` and fill in your values. `.env` is ignored by Git and `.env.example` contains placeholders only.

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `DATABASE_URL` | Yes | — | `postgres://` or `postgresql://` connection string |
| `JWT_SECRET` | Yes | — | Random secret, minimum 32 bytes |
| `WEBHOOK_SECRET` | Yes | — | Random secret, minimum 32 bytes, used for HMAC-SHA256 `X-Signature` verification |
| `PORT` | No | `8080` | HTTP listen port (`1`–`65535`) |
| `ENABLE_EVAL_HOOKS` | No | `false` | Set `true` to mount `POST /api/eval/actors` |
| `DISPATCH_RADIUS_KM` | No | `10` | Max rider dispatch radius in km |
| `DISPATCH_POLL_INTERVAL_MS` | No | `500` | Dispatch worker polling interval in ms |
| `DISPATCH_BATCH_SIZE` | No | `10` | Max offers expired and jobs claimed per tick (`1`–`100`) |
| `DISPATCH_RETRY_DELAY_SECONDS` | No | `5` | Retry backoff when no eligible rider is available |
| `ETA_AVG_SPEED_KMH` | No | `25` | Average speed for straight-line Haversine ETA |
| `ETA_BUFFER_MINUTES` | No | `3` | Non-negative fixed buffer minutes added to ETA |
| `AI_API_KEY` | No | empty | Optional API key for `POST /api/support/ask` (never logged or returned) |
| `AI_MODEL` | No | `gemini-3.5-flash-lite` | Gemini model ID sent to `generateContent` |
| `AI_BASE_URL` | No | `https://generativelanguage.googleapis.com/v1beta` | Google Gemini REST API base URL |
| `TEST_DATABASE_URL` | No | empty | Separate PostgreSQL URL for DB integration tests and `cmd/simulate` |

The server reads configuration from process environment variables directly.

## Migrations

SQL migrations (`migrations/001_init.sql`, `migrations/002_orders_payments.sql`, `migrations/003_rider_dispatch.sql`) are embedded in the binary and tracked in `schema_migrations`. They are additive/idempotent (`IF NOT EXISTS`) and never drop tables or reset data.

Apply migrations explicitly without starting the server:

```bash
set -a
source .env
set +a
go run ./cmd/server -migrate-only
```

Starting the server also safely applies any pending migrations before accepting traffic.

## Run Locally

```bash
set -a
source .env
set +a
go run ./cmd/server
```

Interactive OpenAPI documentation is available at `http://localhost:8080/docs` (raw OpenAPI 3.0.3 JSON at `http://localhost:8080/openapi.json`).

## Tests & Simulation

### Unit Tests (no database required)

```bash
go test ./...
```

Database integration tests automatically skip when `TEST_DATABASE_URL` is unset.

### Database Integration & Concurrency Tests

Always use a separate test database via `TEST_DATABASE_URL` (never the main/production database):

```bash
TEST_DATABASE_URL="postgres://USER:PASSWORD@HOST:5432/TEST_DB?sslmode=require" go test -v -run Integration ./internal/handlers
```

To run the full suite (unit + DB integration):

```bash
TEST_DATABASE_URL="postgres://USER:PASSWORD@HOST:5432/TEST_DB?sslmode=require" go test -v ./...
```

### Scale Simulation (100 Riders / 300 Orders / ~2 Minutes)

The repeatable simulator starts an in-process HTTP server with the real handlers and dispatch workers against `TEST_DATABASE_URL` (it refuses to run if `TEST_DATABASE_URL` is unset or equals `DATABASE_URL`), runs 100 riders and 300 orders over 120 seconds, audits all concurrency invariants in PostgreSQL, and cleans up all rows it created:

```bash
TEST_DATABASE_URL="postgres://USER:PASSWORD@HOST:5432/TEST_DB?sslmode=require" \
  go run ./cmd/simulate -riders 100 -orders 300 -duration 120s -capacity 3 -workers 2
```

### Build & Static Checks

```bash
go fmt ./...
go vet ./...
go build ./...
```

## API Routes & Documentation

- `GET /health` — PostgreSQL readiness check (`200 ok` / `503 service_unavailable`)
- `GET /docs` — OpenAPI documentation UI (zero external CDN dependencies)
- `GET /openapi.json` — Embedded OpenAPI 3.0.3 specification matching implemented handlers
- `POST /api/eval/actors` — Mounted only when `ENABLE_EVAL_HOOKS=true`; creates actors and issues bearer JWTs
- `POST /api/orders` — Requires customer JWT + `Idempotency-Key` header
- `GET /api/orders/:id` — Requires JWT (owning customer, owning restaurant, assigned rider, or admin)
- `POST /api/orders/:id/status` — Requires JWT; validates transitions, ownership, role, and payment before `ACCEPTED`
- `GET /api/orders/:id/track` — Requires JWT; Server-Sent Events stream with immediate DB `snapshot`
- `POST /api/riders/:id/location` — Requires rider `:id` or admin JWT
- `GET /api/riders/:id/offers` — Requires rider `:id` or admin JWT; returns `{"offers":[{"offer_id":"...","order_id":"..."}]}`
- `POST /api/riders/:id/offers/:offerId/accept` — Requires rider `:id` or admin JWT; atomic assignment with expiry and capacity checks
- `POST /api/payments/webhook` — HMAC-SHA256 `X-Signature` verification, 5-minute timestamp tolerance, DB event replay protection
- `POST /api/support/ask` — Requires JWT; grounded in `get_order_snapshot` and `classify_delay_reason` with deterministic fallback

## Test Logins / Tokens Guidance

There is no password login endpoint in this evaluation backend. Authentication uses HS256 JWT bearer tokens signed with `JWT_SECRET` (24h TTL, claims: `sub` = user UUID, `role` in `customer | restaurant | rider | admin`).

Create test actors and receive ready-to-use bearer tokens via `POST /api/eval/actors` (requires `ENABLE_EVAL_HOOKS=true`):

```bash
curl -sS -X POST "http://localhost:${PORT:-8080}/api/eval/actors" \
  -H "Content-Type: application/json" \
  -d '{
    "riders": 2,
    "restaurants": 1,
    "customers": 1,
    "near": {"lat": 26.2183, "lng": 78.1828},
    "rider_capacity": 2
  }'
```

Response (`201 Created`):

```json
{
  "riders": [
    {"id": "<rider-uuid>", "token": "<rider-jwt>", "capacity": 2}
  ],
  "restaurants": [
    {"id": "<restaurant-uuid>", "token": "<restaurant-jwt>"}
  ],
  "customers": [
    {"id": "<customer-uuid>", "token": "<customer-jwt>"}
  ]
}
```

## Endpoint Examples

### Create Order (`POST /api/orders`)

`total` and webhook `data.amount` use **positive integer currency units** (`int64` / PostgreSQL `BIGINT CHECK (> 0)`). Floating-point money values are rejected.

```bash
curl -sS -X POST "http://localhost:${PORT:-8080}/api/orders" \
  -H "Authorization: Bearer <customer-jwt>" \
  -H "Idempotency-Key: ord-demo-001" \
  -H "Content-Type: application/json" \
  -d '{
    "restaurant_id": "<restaurant-uuid>",
    "total": 450,
    "delivery_location": {"lat": 26.2183, "lng": 78.1828}
  }'
```

Response (`201 Created` on create, `200 OK` on identical replay, `409 Conflict` on different payload with same key):

```json
{
  "id": "<order-uuid>",
  "customer_id": "<customer-uuid>",
  "restaurant_id": "<restaurant-uuid>",
  "assigned_rider_id": null,
  "status": "PLACED",
  "payment_status": "PENDING",
  "total": 450,
  "delivery_location": {"lat": 26.2183, "lng": 78.1828},
  "created_at": "2026-12-24T08:00:00Z",
  "updated_at": "2026-12-24T08:00:00Z"
}
```

### Payment Webhook (`POST /api/payments/webhook`)

`X-Signature` format: `t=<unix-seconds>,v1=<hex-hmac-sha256>` computed over `<t>.<raw-request-body>` with `WEBHOOK_SECRET`. Only `payment.succeeded` is supported.

```bash
BODY='{"id":"evt_123","type":"payment.succeeded","data":{"order_id":"<order-uuid>","amount":450}}'
TS=$(date +%s)
SIG=$(printf '%s.%s' "$TS" "$BODY" | openssl dgst -sha256 -hmac "$WEBHOOK_SECRET" -hex | awk '{print $2}')

curl -sS -X POST "http://localhost:${PORT:-8080}/api/payments/webhook" \
  -H "Content-Type: application/json" \
  -H "X-Signature: t=${TS},v1=${SIG}" \
  --data-raw "$BODY"
```

### Transition Order Status (`POST /api/orders/:id/status`)

```bash
curl -sS -X POST "http://localhost:${PORT:-8080}/api/orders/<order-uuid>/status" \
  -H "Authorization: Bearer <restaurant-jwt>" \
  -H "Content-Type: application/json" \
  -d '{"status":"ACCEPTED"}'
```

Allowed transitions: `PLACED -> ACCEPTED -> READY -> PICKED_UP -> DELIVERED`, plus `PLACED -> CANCELLED` and `ACCEPTED -> CANCELLED`. `ACCEPTED` requires `payment_status == SUCCEEDED`. `READY` enqueues a `PENDING` dispatch job transactionally.

### Rider Location, Offers & Accept

```bash
# Update location
curl -sS -X POST "http://localhost:${PORT:-8080}/api/riders/<rider-uuid>/location" \
  -H "Authorization: Bearer <rider-jwt>" \
  -H "Content-Type: application/json" \
  -d '{"lat":26.2183,"lng":78.1828}'

# List active pending offers
curl -sS "http://localhost:${PORT:-8080}/api/riders/<rider-uuid>/offers" \
  -H "Authorization: Bearer <rider-jwt>"

# Accept offer
curl -sS -X POST "http://localhost:${PORT:-8080}/api/riders/<rider-uuid>/offers/<offer-uuid>/accept" \
  -H "Authorization: Bearer <rider-jwt>"
```

### Live Tracking SSE (`GET /api/orders/:id/track`)

```bash
curl -N "http://localhost:${PORT:-8080}/api/orders/<order-uuid>/track" \
  -H "Authorization: Bearer <jwt>" \
  -H "Accept: text/event-stream"
```

Emits `snapshot` immediately from PostgreSQL, then `payment_updated`, `status_updated`, `rider_assigned`, and `location_updated`, plus `: keep-alive` comments every 15 seconds.

### Grounded AI Support (`POST /api/support/ask`)

```bash
curl -sS -X POST "http://localhost:${PORT:-8080}/api/support/ask" \
  -H "Authorization: Bearer <jwt>" \
  -H "Content-Type: application/json" \
  -d '{"order_id":"<order-uuid>","question":"Where is my order?"}'
```

Exposes exactly two authorization-checked tools:
- `get_order_snapshot(order_id)`
- `classify_delay_reason(order_id)`

Falls back deterministically (`mode: "fallback"`) when `AI_API_KEY` is empty (`ai_not_configured`), upstream fails/times out (`ai_provider_unavailable`), or the model answers without invoking `get_order_snapshot` (`ai_missing_tool_calls`).

### Error Format

```json
{"error":{"code":"...","message":"..."}}
```

## Deployment Readiness

- **Production image**: multi-stage `Dockerfile` produces a static Go binary in a minimal Alpine image running as non-root `appuser` with `ca-certificates`.
- **Single long-lived instance**: deploy as a single web service instance (not serverless) so the background dispatch worker and in-memory SSE hub work as documented.
- **Health check**: configure the host health check to `GET /health`.
- **Graceful shutdown**: on `SIGINT`/`SIGTERM`, closes the SSE hub, stops the HTTP server with a 10s timeout, waits for the dispatch worker goroutine to exit, and closes the PostgreSQL pool.
- **Explicit migration step**: run `/app/tomato-live -migrate-only` as a release/pre-deploy command (startup also runs safe idempotent migrations if needed).
- **Required host env vars**: `DATABASE_URL`, `JWT_SECRET`, `WEBHOOK_SECRET`, `PORT` (typically set by host), `ENABLE_EVAL_HOOKS` (`true` for evaluation environments, `false` in production). Optional: `AI_API_KEY`, `AI_MODEL`, `AI_BASE_URL`, `ETA_*`, `DISPATCH_*`.

## Feature Status

| Feature | Status |
| --- | --- |
| Health endpoint (`GET /health`) | Implemented |
| Evaluator actor creation (`POST /api/eval/actors`) | Implemented (feature-flagged) |
| Idempotent order creation (`POST /api/orders`) | Implemented |
| Order lookup & authorization (`GET /api/orders/:id`) | Implemented |
| Transactional order state machine (`POST /api/orders/:id/status`) | Implemented |
| HMAC-signed payment webhook with replay protection (`POST /api/payments/webhook`) | Implemented |
| Rider location ingestion (`POST /api/riders/:id/location`) | Implemented |
| Async dispatch worker, offer expiry & retry, capacity reservation | Implemented |
| Rider offers & atomic acceptance (`GET .../offers`, `POST .../accept`) | Implemented |
| Live SSE tracking with initial DB snapshot (`GET /api/orders/:id/track`) | Implemented |
| Straight-line Haversine ETA calculation | Implemented |
| Grounded AI support with deterministic fallback (`POST /api/support/ask`) | Implemented |
| Embedded OpenAPI 3.0.3 documentation (`GET /docs`, `GET /openapi.json`) | Implemented |
| Multi-stage production `Dockerfile` & `-migrate-only` flag | Implemented |
| Scale simulator (`cmd/simulate`) | Implemented |
| Route batching / surge pricing | Intentionally excluded |

## Known Limitations

- **Single-instance SSE hub**: `internal/tracking/hub.go` is in-memory and does not broadcast across multiple instances. Clients reconnecting receive a fresh DB snapshot.
- **Straight-line ETA**: Uses Haversine distance with fixed average speed and buffer — not road routing or real-time traffic.
- **Single payment event type**: Only `payment.succeeded` is accepted by `POST /api/payments/webhook`.
- **No user login/registration endpoint**: Evaluation tokens are minted via `POST /api/eval/actors` when `ENABLE_EVAL_HOOKS=true`; there is no password/OAuth auth flow.
- **Integer currency units**: `total` and `data.amount` are positive integers (`int64`).
- **PostgreSQL-backed polling**: Dispatch uses `FOR UPDATE SKIP LOCKED` polling (default 500ms) rather than push-based job queues.
- **No automated rate limiting**: Basic request body size limits and HTTP timeouts are enforced, but no distributed rate limiter is included.

## AI Usage Log

- **Runtime AI usage**: Only inside `POST /api/support/ask` (`internal/support/service.go`), using direct `net/http` calls to Google's native Gemini REST API (`POST {AI_BASE_URL}/models/{AI_MODEL}:generateContent` with `x-goog-api-key`) and native function calling limited strictly to `get_order_snapshot` and `classify_delay_reason`.
- **Non-AI deterministic paths**: Auth/JWT validation, order creation, idempotency, state transitions, payment signature verification, dispatch, offer expiry, capacity checks, assignment, SSE broadcasting, Haversine ETA, and delay classification (`internal/support/delay.go`) use deterministic Go and PostgreSQL logic only.
- **Development assistance**: AI coding assistance was used during audit, documentation (`ARCHITECTURE.md`, `README.md`, OpenAPI spec), Dockerfile creation, test hardening, and simulation harness implementation.
