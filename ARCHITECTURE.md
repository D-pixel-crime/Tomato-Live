# Tomato Live Architecture

Tomato Live is a single-instance Go HTTP backend backed by hosted PostgreSQL (no Redis, Kafka, or separate worker service required for the initial deployment).

## High-Level Architecture

```mermaid
flowchart LR
    Client["Customers / Restaurants / Riders / Evaluator"] --> API["Go HTTP Server (Gin)"]
    Pay["Payment Provider"] -->|"POST /api/payments/webhook (HMAC-SHA256)"| API
    API -->|"SQL (pgxpool)"| DB[("Hosted PostgreSQL")]
    API -->|"In-memory pub/sub"| Hub["Tracking Hub (SSE)"]
    Hub -->|"GET /api/orders/:id/track"| Client
    Worker["Background Dispatch Worker Goroutine"] -->|"SKIP LOCKED poll & expiry sweep"| DB
    API -->|"POST /api/support/ask (optional function calling)"| LLM["Google Gemini REST API"]
```

### Deployment Topology

- **One long-lived container/process** hosts the HTTP server, the in-memory SSE hub, and the background dispatch worker goroutine.
- **Do not deploy as a serverless function** and do not horizontally scale without replacing the in-memory SSE hub with a cross-instance pub/sub mechanism.
- **PostgreSQL is the single source of truth** for orders, idempotency keys, webhook deduplication, dispatch jobs, offers, assignments, and rider coordinates.

## Data Model

SQL migrations in `migrations/` are embedded into the binary and tracked in `schema_migrations`:

| Table | Purpose | Key Constraints / Indexes |
| --- | --- | --- |
| `users` | Actor identity & role | `id UUID PK`, `role IN ('customer','restaurant','rider','admin')` |
| `riders` | Rider capacity, status, latest GPS | `user_id PK -> users(id)`, `capacity > 0`, `last_seen_at`, partial index `idx_riders_active_last_seen_geo` |
| `orders` | Order state, payment state, delivery coords | `id UUID PK`, `status` check, `payment_status` check, `total > 0` (`BIGINT`), `assigned_rider_id -> riders(user_id)`, partial index `idx_orders_rider_active` |
| `order_idempotency_keys` | Per-customer order creation idempotency | `PK (customer_id, idempotency_key)`, `request_hash`, `order_id -> orders(id)` |
| `processed_webhook_events` | Payment webhook replay protection | `event_id TEXT PK`, `event_type`, `order_id -> orders(id)` |
| `dispatch_jobs` | Durable async dispatch queue | Partial unique index `idx_dispatch_jobs_one_pending_per_order (order_id) WHERE status = 'PENDING'`, poll index `idx_dispatch_jobs_pending_poll` |
| `dispatch_offers` | Time-bounded offers to riders (30s TTL) | `UNIQUE (order_id, rider_id)`, partial unique index `idx_dispatch_offers_one_pending_per_order`, rider active index `idx_dispatch_offers_rider_pending`, expiry index `idx_dispatch_offers_pending_expiry` |
| `order_assignments` | Authoritative rider-order assignment | `UNIQUE (order_id)`, `UNIQUE (offer_id)`, `status IN ('ASSIGNED','PICKED_UP','DELIVERED')` |
| `schema_migrations` | Applied migration tracking | `version TEXT PK`, `applied_at` |

## Order Lifecycle

```mermaid
stateDiagram-v2
    [*] --> PLACED: POST /api/orders (payment_status=PENDING)
    PLACED --> ACCEPTED: restaurant/admin (requires payment_status=SUCCEEDED)
    PLACED --> CANCELLED: customer/restaurant/admin
    ACCEPTED --> READY: restaurant/admin (enqueues dispatch_job)
    ACCEPTED --> CANCELLED: customer/restaurant/admin
    READY --> PICKED_UP: assigned rider/admin (syncs assignment)
    PICKED_UP --> DELIVERED: assigned rider/admin (syncs assignment)
    DELIVERED --> [*]
    CANCELLED --> [*]
```

- `POST /api/payments/webhook` sets `payment_status = SUCCEEDED` without altering `status`.
- All transitions run inside a transaction holding `SELECT ... FROM orders WHERE id = $1 FOR UPDATE`.

## Dispatch Sequence

```mermaid
sequenceDiagram
    participant Rest as Restaurant
    participant API as HTTP API
    participant DB as PostgreSQL
    participant Worker as Dispatch Worker
    participant Rider as Rider

    Rest->>API: POST /api/orders/:id/status {"status":"READY"}
    API->>DB: Tx: UPDATE orders SET status='READY' + INSERT dispatch_jobs (PENDING)
    API-->>Rest: 200 OK

    loop Every DISPATCH_POLL_INTERVAL_MS
        Worker->>DB: Expire overdue PENDING offers (expires_at <= clock_timestamp()) & re-enqueue retry jobs
        Worker->>DB: Claim 1 due PENDING job (FOR UPDATE SKIP LOCKED)
        Worker->>DB: Lock order -> check existing pending offer -> query eligible nearby riders (bounding box + Haversine)
        Worker->>DB: Lock candidate rider (SAVEPOINT) -> check capacity -> INSERT dispatch_offers (TTL 30s) -> mark job DONE
    end

    Rider->>API: GET /api/riders/:id/offers
    API->>DB: SELECT unexpired PENDING offers for rider
    API-->>Rider: {"offers":[{"offer_id":"...","order_id":"..."}]}

    Rider->>API: POST /api/riders/:id/offers/:offerId/accept
    API->>DB: Tx: lock orders -> dispatch_offers -> riders, validate expiry/state/capacity, mark ACCEPTED, assign order, INSERT order_assignments, cancel pending dispatch_jobs (SKIP LOCKED)
    API-->>Rider: 200 OK
```

## Concurrency & Correctness Guarantees

### Canonical Lock Order (Deadlock Prevention)

All dispatch-related transactions lock rows in the same hierarchy:

1. `dispatch_jobs` (only claimed via `FOR UPDATE SKIP LOCKED`)
2. `orders`
3. `dispatch_offers`
4. `riders` (at most **one** rider row lock held at a time via `SAVEPOINT check_rider`)

During offer acceptance, cancelling any stray pending `dispatch_jobs` uses `FOR UPDATE SKIP LOCKED` so it never blocks waiting on a worker holding a job lock.

### Double-Assignment Protection

- Partial unique index `idx_dispatch_offers_one_pending_per_order` prevents more than one active `PENDING` offer per order.
- Conditional `UPDATE dispatch_offers ... WHERE status = 'PENDING' AND expires_at > $now` prevents accepting an expired or already-accepted offer even before the expiry sweeper runs.
- Conditional `UPDATE orders SET assigned_rider_id = $1 ... WHERE status = 'READY' AND assigned_rider_id IS NULL`.
- `order_assignments` enforces `UNIQUE (order_id)` and `UNIQUE (offer_id)`.

### Rider Capacity Reservation

- Each unexpired `PENDING` offer reserves one slot of `riders.capacity`.
- Before creating an offer or accepting one, the transaction holds `FOR UPDATE` on the rider row and verifies:
  `COUNT(assigned orders in READY/PICKED_UP) + COUNT(unexpired PENDING offers) < riders.capacity`.
- `UNIQUE (order_id, rider_id)` prevents re-offering the same order to the same rider after an offer expires.

### Payment Webhook Verification

1. Request body bounded to 1 MiB (`http.MaxBytesReader`).
2. `X-Signature` parsed strictly as `t=<unix-seconds>,v1=<hex-hmac-sha256>`.
3. HMAC-SHA256 computed over `<t>.<raw-request-body>` using `WEBHOOK_SECRET` and compared with `hmac.Equal`.
4. Timestamp skew checked against `±5 minutes` *after* HMAC validation.
5. Inside a transaction holding `FOR UPDATE` on the order: `event_id` checked/inserted in `processed_webhook_events` (`PRIMARY KEY`), exact amount checked against `orders.total`, and `payment_status` updated to `SUCCEEDED`.
6. Reusing an already-processed `event_id` on the same or a different order returns `200 {"already_processed":true}` without mutating payment state.

## SSE Tracking Design

- `GET /api/orders/:id/track` authorizes the caller using `orders.CanAccess` before subscribing or opening the stream.
- Subscribes to the in-memory `tracking.Hub` **before** reading the initial fresh database snapshot so concurrent committed updates are not missed.
- Re-checks authorization on the fresh snapshot, sets SSE headers (`text/event-stream`, `no-cache, no-transform`, `keep-alive`, `X-Accel-Buffering: no`), and immediately emits `event: snapshot`.
- Subsequent events (`payment_updated`, `status_updated`, `rider_assigned`, `location_updated`) are emitted after commits via `HubPublisher`, reading fresh database snapshots.
- Slow subscribers do not block publishers: when a subscriber's 16-event buffer fills, older queued snapshots are drained and replaced with the newest snapshot.
- Heartbeat comment `: keep-alive` is sent every 15 seconds; disconnect or hub close unsubscribes and closes the channel cleanly.
- HTTP `WriteTimeout` is intentionally omitted on `http.Server` so long-lived SSE streams are not terminated prematurely.

## ETA Assumptions

- Straight-line great-circle distance computed with Haversine (`dispatch.HaversineKM`), **not** road routing or live traffic:
  `minutes = ceil((distance_km / ETA_AVG_SPEED_KMH) * 60) + ETA_BUFFER_MINUTES`
- Defaults: `ETA_AVG_SPEED_KMH=25`, `ETA_BUFFER_MINUTES=3`.
- Returns `eta: null` when no rider is assigned, no rider location is recorded, or the order is `DELIVERED`/`CANCELLED`.

## Key Trade-offs

- **PostgreSQL queue over Redis/Kafka**: Fewer moving parts and transactional enqueueing with order state transitions, at the cost of polling latency and higher DB load at very large scale.
- **In-memory SSE hub**: Simple, zero-dependency, fast for a single instance; does not broadcast across multiple server instances (reconnecting clients still catch up from the initial DB snapshot).
- **Straight-line Haversine ETA**: Zero external routing dependency and deterministic, but underestimates travel time on indirect road networks or heavy traffic.
- **Integer currency units (`BIGINT`)**: Avoids floating-point rounding bugs; assumes caller and webhook agree on the integer unit (e.g., paise/cents or whole units).
- **Direct Gemini REST API function calling with deterministic fallback**: No heavy agent framework or RAG; calls `POST {AI_BASE_URL}/models/{AI_MODEL}:generateContent` with `x-goog-api-key`, preserves `thoughtSignature` across turns, and exposes only two tightly scoped, authorization-checked tools (`get_order_snapshot`, `classify_delay_reason`).
