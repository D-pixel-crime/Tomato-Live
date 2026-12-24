# Tomato Live

Backend service for the Tomato Live engineering evaluation (Milestone 1: foundation, database, auth/roles, evaluator actor-creation hook; Milestone 2: order APIs, order state machine, idempotent order creation, and signed payment webhook; Milestone 3: rider location ingestion, nearby-rider selection, asynchronous dispatch jobs, offers, expiry/retry, and concurrency-safe assignment; Milestone 4: live SSE order tracking, straight-line Haversine ETA estimation, and grounded AI support with deterministic fallback).

## Requirements

- Go (matching `go.mod`)
- PostgreSQL reachable via `DATABASE_URL`

## Configuration

Copy `.env.example` to `.env` if you do not already have one, and fill in real values:

- `PORT` (optional, default `8080`): HTTP listen port (`1`-`65535`).
- `DATABASE_URL` (required): `postgres://` or `postgresql://` connection string.
- `JWT_SECRET` (required): random secret at least 32 bytes long.
- `WEBHOOK_SECRET` (required): random secret at least 32 bytes long, used to verify `X-Signature` on `POST /api/payments/webhook`.
- `ENABLE_EVAL_HOOKS` (optional, default `false`): set to `true` to enable `POST /api/eval/actors`.
- `DISPATCH_RADIUS_KM` (optional, default `10.0`): maximum dispatch radius in kilometers (bounding-box pre-filter followed by Haversine distance ordering and exact cutoff).
- `DISPATCH_POLL_INTERVAL_MS` (optional, default `500`): background dispatch worker polling interval in milliseconds.
- `DISPATCH_BATCH_SIZE` (optional, default `10`, range `1`-`100`): max offers expired and max dispatch jobs claimed per worker tick.
- `DISPATCH_RETRY_DELAY_SECONDS` (optional, default `5`): delay before retrying a dispatch job when no eligible rider is available.
- `ETA_AVG_SPEED_KMH` (optional, default `25.0`): average speed in km/h used for straight-line Haversine ETA estimation.
- `ETA_BUFFER_MINUTES` (optional, default `3`): fixed non-negative buffer in minutes added to the Haversine ETA estimate.
- `AI_API_KEY` (optional): API key for the OpenAI-compatible Chat Completions provider used by `POST /api/support/ask`. Never logged or returned in API responses. When omitted, the endpoint returns a deterministic fallback response.
- `AI_MODEL` (optional, default `gpt-4o-mini`): model identifier sent to the AI provider.
- `AI_BASE_URL` (optional, default `https://api.openai.com/v1`): base URL for the OpenAI-compatible Chat Completions API (`/chat/completions` is appended).
- `TEST_DATABASE_URL` (optional): connection string used by opt-in database integration tests.

The server reads configuration from process environment variables directly.

## Run Locally

```bash
set -a
source .env
set +a
go run ./cmd/server
```

SQL migrations in `migrations/` (`001_init.sql`, `002_orders_payments.sql`, `003_rider_dispatch.sql`) are embedded and applied automatically on startup using the `schema_migrations` table. No PostgreSQL UUID extensions are required because IDs are generated in Go.

## Currency Assumption

For this MVP, order `total` and payment webhook `data.amount` are **positive integer currency units** (`int64` in Go, `BIGINT CHECK (> 0)` in PostgreSQL). Floating-point money values are rejected. The same unit is used across storage, responses, and webhook validation.

## Routes

- `GET /health` — checks PostgreSQL connectivity.
- `POST /api/eval/actors` — enabled only when `ENABLE_EVAL_HOOKS=true`. Creates riders, restaurants, and customers, persists them to PostgreSQL, seeds rider coordinates near `near`, and returns issued JWT bearer tokens.
- `POST /api/orders` — requires customer JWT and `Idempotency-Key` header. Creates an order starting at `status=PLACED` and `payment_status=PENDING`. Reusing the same `(customer_id, Idempotency-Key)` with the same payload returns the existing order (`200 OK`); reusing it with a different payload returns `409 Conflict`.
- `GET /api/orders/:id` — requires JWT. Accessible only to the owning customer, relevant restaurant, assigned rider, or admin. Preserved as the initial tracking snapshot endpoint.
- `GET /api/orders/:id/track` — requires JWT. Authorizes the caller with the same order access rules before opening a Server-Sent Events (SSE) stream. Sends an immediate `snapshot` event on connect, then pushes updated JSON snapshots when order status, payment status, rider assignment, rider location, or ETA changes.
- `POST /api/support/ask` — requires JWT. Authorizes access to `order_id`, grounds answers in real database state via native tool calls (`get_order_snapshot`, `classify_delay_reason`), and falls back deterministically when `AI_API_KEY` is missing or the provider is unavailable.
- `POST /api/orders/:id/status` — requires JWT. Validates state transitions, ownership, role permissions, and payment completion before `ACCEPTED`. Transitioning to `READY` enqueues a `PENDING` dispatch job in the same database transaction without running rider selection inside the HTTP request.
- `POST /api/riders/:id/location` — requires JWT matching rider `:id` or `admin`. Updates the rider's latest `lat`, `lng`, and `last_seen_at` on the existing `riders` table.
- `GET /api/riders/:id/offers` — requires JWT matching rider `:id` or `admin`. Returns active unexpired pending offers as `{"offers":[{"offer_id":"...","order_id":"..."}]}`.
- `POST /api/riders/:id/offers/:offerId/accept` — requires JWT matching rider `:id` or `admin`. Atomically validates offer ownership, status, expiry (against PostgreSQL `clock_timestamp()`), order state, and reserved rider capacity, then converts the pending offer into an assignment.
- `POST /api/payments/webhook` — verifies `X-Signature` HMAC-SHA256 over `<t>.<raw-request-body>` using `WEBHOOK_SECRET`, enforces a 5-minute timestamp tolerance, deduplicates `event_id` in PostgreSQL, verifies order existence and exact amount match, and updates `payment_status` to `SUCCEEDED` without altering order `status`.

## Order API Examples

### Create Order (`POST /api/orders`)

Headers:
- `Authorization: Bearer <customer-jwt>`
- `Idempotency-Key: <unique-key>`
- `Content-Type: application/json`

Request (`customer_id` is taken from the JWT and is rejected if sent in the body):

```json
{
  "restaurant_id": "<restaurant-user-uuid>",
  "total": 450,
  "delivery_location": {"lat": 26.2183, "lng": 78.1828}
}
```

Response (`201 Created` on first creation, `200 OK` on idempotent replay):

```json
{
  "id": "11111111-1111-1111-1111-111111111111",
  "customer_id": "22222222-2222-2222-2222-222222222222",
  "restaurant_id": "33333333-3333-3333-3333-333333333333",
  "assigned_rider_id": null,
  "status": "PLACED",
  "payment_status": "PENDING",
  "total": 450,
  "delivery_location": {"lat": 26.2183, "lng": 78.1828},
  "created_at": "2026-12-24T08:00:00Z",
  "updated_at": "2026-12-24T08:00:00Z"
}
```

### Update Order Status (`POST /api/orders/:id/status`)

```json
{"status": "ACCEPTED"}
```

### Order State Transitions

Allowed forward flow:

```
PLACED -> ACCEPTED -> READY -> PICKED_UP -> DELIVERED
```

Cancellation is allowed only before `READY`:

```
PLACED -> CANCELLED
ACCEPTED -> CANCELLED
```

`DELIVERED` and `CANCELLED` are terminal states. All other transitions are rejected with `409 Conflict`.

Role permissions:
- `PLACED -> ACCEPTED`: owning `restaurant` or `admin`. Requires `payment_status == SUCCEEDED` (otherwise `409 payment_required`).
- `ACCEPTED -> READY`: owning `restaurant` or `admin`.
- `READY -> PICKED_UP`: assigned `rider` or `admin`.
- `PICKED_UP -> DELIVERED`: assigned `rider` or `admin`.
- `PLACED -> CANCELLED` / `ACCEPTED -> CANCELLED`: owning `customer`, owning `restaurant`, or `admin`.

## Dispatch Lifecycle & Concurrency Safety

### Status Sets

- **Dispatch jobs** (`dispatch_jobs.status`):
  - `PENDING`: waiting to be claimed once `available_at <= clock_timestamp()`.
  - `DONE`: completed (an offer was created, or an unexpired pending offer already existed).
  - `CANCELLED`: order is no longer `READY` or is already assigned.
- **Offers** (`dispatch_offers.status`):
  - `PENDING`: active offer awaiting rider acceptance; reserves one capacity slot while `expires_at > clock_timestamp()`.
  - `ACCEPTED`: accepted before expiry and converted into an assignment.
  - `EXPIRED`: passed `expires_at` (`created_at + 30s`) without acceptance.
- **Assignments** (`order_assignments.status`):
  - `ASSIGNED`: rider accepted the offer; `orders.assigned_rider_id` is set in the same transaction.
  - `PICKED_UP`: synced when the order transitions to `PICKED_UP`.
  - `DELIVERED`: synced when the order transitions to `DELIVERED`.

### Worker Polling Strategy & No-Rider Retries

A single lightweight goroutine runs inside the Go server process using PostgreSQL as the durable queue:

1. Every `DISPATCH_POLL_INTERVAL_MS` (default `500ms`), the worker first expires up to `DISPATCH_BATCH_SIZE` overdue `PENDING` offers (`expires_at <= clock_timestamp()`). For each offer expired, it enqueues a new `PENDING` dispatch job (using `ON CONFLICT (order_id) WHERE status = 'PENDING' DO NOTHING`) in the same transaction if the order is still `READY` and unassigned.
2. It then claims due `PENDING` jobs one by one (up to `DISPATCH_BATCH_SIZE`) with `SELECT ... FOR UPDATE SKIP LOCKED`.
3. For each claimed job, it filters active riders with `last_seen_at` within the last `60` seconds, inside a geographic bounding box (`DISPATCH_RADIUS_KM`, default `10km`), not previously offered this order, and ordered by Haversine distance ascending.
4. When no eligible rider is available, the job stays `PENDING`, increments `attempts`, records `last_error = 'no_eligible_rider'`, and shifts `available_at` forward by `DISPATCH_RETRY_DELAY_SECONDS` (default `5s`) so the worker never spins in a busy loop.

### Double-Assignment & Capacity Protections

- **At most one pending offer per order**: enforced by partial unique index `idx_dispatch_offers_one_pending_per_order` on `dispatch_offers (order_id) WHERE status = 'PENDING'`.
- **No repeat offers to the same rider**: enforced by `UNIQUE (order_id, rider_id)` on `dispatch_offers` plus the candidate `NOT EXISTS` filter.
- **Never over-reserve or exceed rider capacity**: each unexpired `PENDING` offer counts as a reserved slot. Before inserting an offer or accepting one, the transaction locks the rider row (`SELECT ... FROM riders WHERE user_id = $1 FOR UPDATE`) and re-counts `active assigned orders (READY/PICKED_UP) + unexpired pending offers` against `riders.capacity`. When trying multiple candidates in dispatch, a `SAVEPOINT` ensures at most one rider row lock is held at a time to prevent cross-order deadlocks.
- **Never assign two riders to one order**: acceptance locks rows in canonical order (`orders` → `dispatch_offers` → `riders`), checks ownership, `status = 'PENDING'`, `clock_timestamp() < expires_at` (catching late acceptance even before the expiry worker runs), `orders.status = 'READY'`, `orders.assigned_rider_id IS NULL`, and reserved capacity. It then performs conditional updates (`WHERE status = 'PENDING' AND expires_at > $now`, `WHERE status = 'READY' AND assigned_rider_id IS NULL`) and inserts into `order_assignments` which enforces `UNIQUE (order_id)` and `UNIQUE (offer_id)`.
- **Expiry vs. acceptance race**: both paths lock `orders` then `dispatch_offers` in the same order and check offer status and `clock_timestamp()` against `expires_at`. Stray pending job cancellation during acceptance uses `FOR UPDATE SKIP LOCKED` to avoid waiting on `dispatch_jobs` while holding the order lock.

## Payment Webhook Example

Only `payment.succeeded` is supported; other event types return `400 unsupported_event_type`.

Signature format:

```
X-Signature: t=<unix-seconds>,v1=<hex-hmac-sha256>
```

The HMAC-SHA256 is computed over the exact string `<t>.<raw-request-body>` using `WEBHOOK_SECRET`.

Example command to generate the signature and send the webhook:

```bash
BODY='{"id":"evt_123","type":"payment.succeeded","data":{"order_id":"<order-uuid>","amount":450}}'
TS=$(date +%s)
SIG=$(printf '%s.%s' "$TS" "$BODY" | openssl dgst -sha256 -hmac "$WEBHOOK_SECRET" -hex | awk '{print $2}')

curl -sS -X POST "http://localhost:${PORT:-8080}/api/payments/webhook" \
  -H "Content-Type: application/json" \
  -H "X-Signature: t=${TS},v1=${SIG}" \
  --data-raw "$BODY"
```

## Live Tracking (SSE) & ETA

### Single-Instance Limitation

The initial deployment uses **one application instance**. Live SSE updates are fanned out by a small in-memory pub/sub hub (`internal/tracking/hub.go`). **This hub does not support cross-instance broadcasting.** PostgreSQL remains the source of truth: every newly connecting or reconnecting client receives a fresh database snapshot immediately upon opening the stream, even if it missed earlier events.

### SSE Event Format

`GET /api/orders/:id/track` responds with:
- `Content-Type: text/event-stream; charset=utf-8`
- `Cache-Control: no-cache, no-transform`
- `Connection: keep-alive`
- `X-Accel-Buffering: no`

Event names:
- `snapshot` — sent immediately upon connection from fresh database state.
- `payment_updated` — sent after a new `payment.succeeded` webhook commits.
- `status_updated` — sent after an order status transition commits.
- `rider_assigned` — sent after a rider accepts an offer and is assigned.
- `location_updated` — sent when an assigned rider updates coordinates (affecting active `READY`/`PICKED_UP` orders).

All events carry the same JSON structure:

```json
{
  "order_id": "11111111-1111-1111-1111-111111111111",
  "status": "PICKED_UP",
  "payment_status": "SUCCEEDED",
  "assigned_rider_id": "44444444-4444-4444-4444-444444444444",
  "delivery_location": {"lat": 26.25, "lng": 78.18},
  "rider_location": {"lat": 26.23, "lng": 78.18, "last_seen_at": "2026-12-24T08:59:50Z"},
  "eta": {"distance_km": 2.22, "minutes": 9, "avg_speed_kmh": 25, "buffer_minutes": 3},
  "updated_at": "2026-12-24T08:59:50Z"
}
```

Idle connections receive `: keep-alive` comments every 15 seconds. When a client disconnects (or the server shuts down), the subscription is removed and its channel is closed so no goroutines or map entries leak.

### SSE Curl Example

```bash
curl -N "http://localhost:${PORT:-8080}/api/orders/<order-uuid>/track" \
  -H "Authorization: Bearer <jwt>" \
  -H "Accept: text/event-stream"
```

### ETA Assumptions

ETA is a **simple straight-line estimate** calculated from the latest rider coordinate to the delivery coordinate using the Haversine formula—it is **not** road-routing or traffic data:

```
minutes = ceil((distance_km / ETA_AVG_SPEED_KMH) * 60) + ETA_BUFFER_MINUTES
```

- Defaults: `ETA_AVG_SPEED_KMH=25.0`, `ETA_BUFFER_MINUTES=3`.
- Recalculated on every snapshot, rider location update, rider assignment, and status change.
- Returns `eta: null` when there is no assigned rider, no recorded rider location, or the order is terminal (`DELIVERED` or `CANCELLED`).

## Grounded AI Support (`POST /api/support/ask`)

### Request & Response

Request (bounded to 500 characters for `question`, unknown fields rejected):

```bash
curl -sS -X POST "http://localhost:${PORT:-8080}/api/support/ask" \
  -H "Authorization: Bearer <jwt>" \
  -H "Content-Type: application/json" \
  -d '{"order_id":"<order-uuid>","question":"Where is my order?"}'
```

Response (`200 OK`, deterministic fallback example when `AI_API_KEY` is not set):

```json
{
  "order_id": "11111111-1111-1111-1111-111111111111",
  "question": "Where is my order?",
  "answer": "Order 11111111-1111-1111-1111-111111111111 is currently READY (payment: SUCCEEDED). Rider 44444444-4444-4444-4444-444444444444 is assigned, but rider location is unavailable. ETA is currently unavailable. Status note (rider_location_missing, not confirmed): A rider is assigned, but rider location data is unavailable so movement and ETA cannot be confirmed.",
  "mode": "fallback",
  "fallback_reason": "ai_not_configured",
  "model": null,
  "tool_calls": [
    {"name": "get_order_snapshot", "arguments": {"order_id": "11111111-1111-1111-1111-111111111111"}},
    {"name": "classify_delay_reason", "arguments": {"order_id": "11111111-1111-1111-1111-111111111111"}}
  ],
  "snapshot": { "...": "same schema as SSE snapshot" },
  "delay": {
    "order_id": "11111111-1111-1111-1111-111111111111",
    "reason": "rider_location_missing",
    "confirmed": false,
    "summary": "A rider is assigned, but rider location data is unavailable so movement and ETA cannot be confirmed.",
    "evidence": [
      "order status is READY",
      "assigned_rider_id is 44444444-4444-4444-4444-444444444444",
      "rider coordinates or last_seen_at are missing in the database"
    ]
  }
}
```

### Exposed Application Tools

The support endpoint calls the configured OpenAI-compatible Chat Completions API directly over `net/http` (no agent framework or RAG) and exposes **exact** two tool definitions:

- `get_order_snapshot(order_id)` — authorizes the caller and fetches the real order status, payment status, assigned rider, latest rider location, and straight-line ETA (or `null`).
- `classify_delay_reason(order_id)` — authorizes the caller and runs deterministic backend rules against PostgreSQL facts (`payment_pending`, `awaiting_restaurant_acceptance`, `restaurant_preparation_delayed`, `awaiting_rider_acceptance`, `no_rider_available_after_expired_offers`, `no_eligible_rider_available`, `awaiting_rider_assignment`, `rider_location_missing`, `rider_location_stale`, `on_track`, `order_delivered`, `order_cancelled`, `insufficient_data`), returning `confirmed` and `evidence` so missing data is never conflated with a confirmed delay reason.

Tool execution enforces that `order_id` matches the authorized request order ID and re-checks order access rules.

### Fallback Behavior

When `AI_API_KEY` is missing, the AI provider returns an error or times out (`15s` timeout), or the model responds without calling `get_order_snapshot`, the backend returns a clearly marked fallback response (`"mode": "fallback"`) built strictly from the same `get_order_snapshot` and `classify_delay_reason` backend results:
- `ai_not_configured` — `AI_API_KEY` is empty.
- `ai_provider_unavailable` — upstream HTTP error, timeout, or invalid provider response.
- `ai_missing_tool_calls` — model answered without invoking `get_order_snapshot`.

`AI_API_KEY` is never logged or echoed in error messages or responses.

### AI Usage Log

- **Where AI is used**: Only inside `POST /api/support/ask` (`internal/support/service.go`) to turn grounded tool outputs from `get_order_snapshot` and `classify_delay_reason` into a concise natural-language reply via native Chat Completions tool calling.
- **Where AI is NOT used**: Order creation, idempotency, state transitions, payment verification, rider dispatch/offers/assignment, SSE broadcasting, Haversine ETA calculation, authorization, and delay classification (`internal/support/delay.go`) are all deterministic Go and PostgreSQL logic.

## Error Format

All errors return JSON:

```json
{"error":{"code":"...","message":"..."}}
```

## Tests

Unit tests:

```bash
go test ./...
```

Opt-in PostgreSQL integration tests (requires a disposable or test database):

```bash
TEST_DATABASE_URL="postgres://USER:PASSWORD@HOST:5432/DATABASE?sslmode=require" go test -v ./...
```
