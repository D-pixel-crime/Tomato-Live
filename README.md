# Tomato Live

Backend service for the Tomato Live engineering evaluation (Milestone 1: foundation, database, auth/roles, evaluator actor-creation hook; Milestone 2: order APIs, order state machine, idempotent order creation, and signed payment webhook).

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
- `TEST_DATABASE_URL` (optional): connection string used by opt-in database integration tests.

The server reads configuration from process environment variables directly.

## Run Locally

```bash
set -a
source .env
set +a
go run ./cmd/server
```

SQL migrations in `migrations/` (`001_init.sql`, `002_orders_payments.sql`) are embedded and applied automatically on startup using the `schema_migrations` table. No PostgreSQL UUID extensions are required because IDs are generated in Go.

## Currency Assumption

For this MVP, order `total` and payment webhook `data.amount` are **positive integer currency units** (`int64` in Go, `BIGINT CHECK (> 0)` in PostgreSQL). Floating-point money values are rejected. The same unit is used across storage, responses, and webhook validation.

## Routes

- `GET /health` — checks PostgreSQL connectivity.
- `POST /api/eval/actors` — enabled only when `ENABLE_EVAL_HOOKS=true`. Creates riders, restaurants, and customers, persists them to PostgreSQL, seeds rider coordinates near `near`, and returns issued JWT bearer tokens.
- `POST /api/orders` — requires customer JWT and `Idempotency-Key` header. Creates an order starting at `status=PLACED` and `payment_status=PENDING`. Reusing the same `(customer_id, Idempotency-Key)` with the same payload returns the existing order (`200 OK`); reusing it with a different payload returns `409 Conflict`.
- `GET /api/orders/:id` — requires JWT. Accessible only to the owning customer, relevant restaurant, assigned rider, or admin.
- `POST /api/orders/:id/status` — requires JWT. Validates state transitions, ownership, role permissions, and payment completion before `ACCEPTED`.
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
