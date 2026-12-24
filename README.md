# Tomato Live

Backend service for the Tomato Live engineering evaluation (Milestone 1: foundation, database, auth/roles, evaluator actor-creation hook; Milestone 2: order APIs, order state machine, idempotent order creation, and signed payment webhook; Milestone 3: rider location ingestion, nearby-rider selection, asynchronous dispatch jobs, offers, expiry/retry, and concurrency-safe assignment).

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
- `GET /api/orders/:id` — requires JWT. Accessible only to the owning customer, relevant restaurant, assigned rider, or admin.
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
