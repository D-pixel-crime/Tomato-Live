# Tomato Live

A Go backend for food ordering and delivery, featuring transactional order management, secure payment webhooks, concurrency-safe rider dispatch, real-time order tracking, and Gemini-powered AI support.

**Live API:** https://tomato-live-xvun.onrender.com  
**API Documentation:** https://tomato-live-xvun.onrender.com/docs

## Features

- **Order Management:** Idempotent order creation and transactional order state transitions.
- **Payment Processing:** HMAC-SHA256 signed webhooks with timestamp validation and replay protection.
- **Rider Dispatch:** Asynchronous dispatch, location-based rider selection, offer expiry, retries, and capacity reservation.
- **Real-time Tracking:** Server-Sent Events (SSE) with database snapshots, status updates, and rider locations.
- **ETA Calculation:** Haversine-based distance and delivery time estimation.
- **AI Support:** Google Gemini integration with native function calling, grounded order information, and deterministic fallback.
- **API Documentation:** Embedded OpenAPI specification and interactive documentation.

## Architecture

Tomato Live runs as a single Go process containing:

- HTTP API server
- Background dispatch worker
- In-memory SSE event hub

PostgreSQL handles persistent data, transactions, dispatch jobs, and concurrency control.

See [ARCHITECTURE.md](ARCHITECTURE.md) for the system architecture, database design, order lifecycle, and dispatch flow.

## Tech Stack

- **Language:** Go
- **Database:** PostgreSQL
- **Database Driver:** pgx
- **AI:** Google Gemini REST API
- **API Documentation:** OpenAPI 3.0.3
- **Deployment:** Docker, Render
- **Testing:** Go testing, integration tests, concurrency tests, and scale simulator

## Getting Started

### Prerequisites

- Go version specified in `go.mod`
- PostgreSQL database
- Google Gemini API key (optional; deterministic fallback is available)

### Configuration

Copy the example environment file:

```bash
cp .env.example .env
```

Configure the following variables:

| Variable | Description |
| --- | --- |
| `DATABASE_URL` | PostgreSQL connection string |
| `JWT_SECRET` | JWT signing secret (minimum 32 bytes) |
| `WEBHOOK_SECRET` | HMAC webhook signing secret (minimum 32 bytes) |
| `PORT` | HTTP server port (default: `8080`) |
| `ENABLE_EVAL_HOOKS` | Enables evaluator actor creation |
| `AI_API_KEY` | Google Gemini API key |
| `AI_MODEL` | Gemini model (default: `gemini-3.5-flash-lite`) |
| `AI_BASE_URL` | Gemini API base URL |
| `TEST_DATABASE_URL` | Separate database for integration tests and simulation |

Optional dispatch and ETA settings are available in `.env.example`.

Never commit `.env` or production credentials.

### Run Locally

Load environment variables and start the server:

```bash
set -a
source .env
set +a

go run ./cmd/server
```

The server automatically applies pending database migrations during startup.

To run migrations separately:

```bash
go run ./cmd/server -migrate-only
```

Local API documentation:

- http://localhost:8080/docs
- http://localhost:8080/openapi.json

## API Overview

| Method | Endpoint | Description |
| --- | --- | --- |
| GET | `/health` | Service and database health |
| GET | `/docs` | Interactive API documentation |
| GET | `/openapi.json` | OpenAPI specification |
| POST | `/api/eval/actors` | Create evaluation actors and JWTs |
| POST | `/api/orders` | Create an order |
| GET | `/api/orders/:id` | Retrieve an order |
| POST | `/api/orders/:id/status` | Update order status |
| GET | `/api/orders/:id/track` | Live order tracking through SSE |
| POST | `/api/riders/:id/location` | Update rider location |
| GET | `/api/riders/:id/offers` | Retrieve rider offers |
| POST | `/api/riders/:id/offers/:offerId/accept` | Accept a delivery offer |
| POST | `/api/payments/webhook` | Process signed payment events |
| POST | `/api/support/ask` | Ask the AI order support assistant |

## Authentication

The API uses JWT bearer-token authentication with HS256 signing.

For evaluation, test actors and their tokens can be created through:

`POST /api/eval/actors`

This endpoint is available when `ENABLE_EVAL_HOOKS=true`.

Example:

```bash
curl -X POST "http://localhost:8080/api/eval/actors" \
  -H "Content-Type: application/json" \
  -d '{
    "riders": 2,
    "restaurants": 1,
    "customers": 1,
    "near": {
      "lat": 26.2183,
      "lng": 78.1828
    },
    "rider_capacity": 2
  }'
```

The response contains actor IDs and their corresponding JWT tokens.

## Order Lifecycle

The main order lifecycle is:

```text
PLACED
   |
   v
ACCEPTED
   |
   v
READY
   |
   v
PICKED_UP
   |
   v
DELIVERED
```

After an order becomes `READY`, a dispatch job is enqueued transactionally. The background worker finds eligible riders, creates delivery offers, and handles expiry and retries.

Payment must be `SUCCEEDED` before an order can transition to `ACCEPTED`.

## Payment Webhook

Payment events are authenticated using HMAC-SHA256.

The signature is calculated over the timestamp and raw request body:

```bash
BODY='{"id":"evt_123","type":"payment.succeeded","data":{"order_id":"<order-uuid>","amount":450}}'

TS=$(date +%s)

SIG=$(printf '%s.%s' "$TS" "$BODY" \
  | openssl dgst -sha256 -hmac "$WEBHOOK_SECRET" -hex \
  | awk '{print $2}')

curl -X POST "http://localhost:8080/api/payments/webhook" \
  -H "Content-Type: application/json" \
  -H "X-Signature: t=${TS},v1=${SIG}" \
  --data-raw "$BODY"
```

The webhook includes timestamp validation and database-backed event replay protection.

## Real-time Tracking

Order tracking uses Server-Sent Events.

```bash
curl -N "http://localhost:8080/api/orders/<order-uuid>/track" \
  -H "Authorization: Bearer <jwt>" \
  -H "Accept: text/event-stream"
```

The stream provides an initial database snapshot followed by payment, order status, rider assignment, and location events.

## AI Support

The support endpoint uses Google's native Gemini API with function calling.

```bash
curl -X POST "http://localhost:8080/api/support/ask" \
  -H "Authorization: Bearer <jwt>" \
  -H "Content-Type: application/json" \
  -d '{
    "order_id": "<order-uuid>",
    "question": "Where is my order?"
  }'
```

The model has access to two authorization-checked tools:

- `get_order_snapshot(order_id)`
- `classify_delay_reason(order_id)`

The AI response is grounded in application data. A deterministic fallback is used when the AI provider is unavailable or does not return the required tool calls.

## Testing

### Unit Tests

```bash
go test ./...
```

### Database Integration Tests

Set `TEST_DATABASE_URL` to a separate PostgreSQL database:

```bash
TEST_DATABASE_URL="postgres://USER:PASSWORD@HOST:5432/TEST_DB?sslmode=require" \
  go test -v ./...
```

### Scale Simulation

The simulator exercises the dispatch system with 100 riders and 300 orders over approximately two minutes. It audits concurrency invariants and cleans up the records it creates.

```bash
TEST_DATABASE_URL="postgres://USER:PASSWORD@HOST:5432/TEST_DB?sslmode=require" \
  go run ./cmd/simulate \
  -riders 100 \
  -orders 300 \
  -duration 120s \
  -capacity 3 \
  -workers 2
```

The simulator requires a separate test database and refuses to run against `DATABASE_URL`.

### Build and Static Checks

```bash
go fmt ./...
go vet ./...
go build ./...
```

## Production Deployment

Tomato Live is deployed as a Docker-based Render Web Service.

| Resource | URL |
| --- | --- |
| API | https://tomato-live-xvun.onrender.com |
| API Documentation | https://tomato-live-xvun.onrender.com/docs |
| OpenAPI Specification | https://tomato-live-xvun.onrender.com/openapi.json |
| Health Check | https://tomato-live-xvun.onrender.com/health |

Check service and database readiness:

```bash
curl -i --retry 10 --retry-delay 5 --retry-connrefused --max-time 120 \
  https://tomato-live-xvun.onrender.com/health
```

Expected response:

```json
{
  "database": "ok",
  "status": "ok"
}
```

The production deployment has passed end-to-end smoke testing, including authentication, idempotency, payment webhook verification, rider dispatch, SSE tracking, order completion, and live Gemini function calling.

Production environment variables and credentials are configured through Render.

## AI Usage

Google Gemini is used exclusively for the AI support endpoint through its native REST API and function-calling interface.

Authentication, order processing, payment verification, dispatch, concurrency control, tracking, and ETA calculation are implemented using deterministic Go and PostgreSQL logic.