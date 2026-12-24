CREATE TABLE IF NOT EXISTS orders (
    id UUID PRIMARY KEY,
    customer_id UUID NOT NULL REFERENCES users(id),
    restaurant_id UUID NOT NULL REFERENCES users(id),
    assigned_rider_id UUID NULL REFERENCES riders(user_id),
    status TEXT NOT NULL CHECK (status IN ('PLACED', 'ACCEPTED', 'READY', 'PICKED_UP', 'DELIVERED', 'CANCELLED')),
    payment_status TEXT NOT NULL CHECK (payment_status IN ('PENDING', 'SUCCEEDED')),
    total BIGINT NOT NULL CHECK (total > 0),
    delivery_lat DOUBLE PRECISION NOT NULL CHECK (delivery_lat >= -90 AND delivery_lat <= 90),
    delivery_lng DOUBLE PRECISION NOT NULL CHECK (delivery_lng >= -180 AND delivery_lng <= 180),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_orders_customer_id ON orders (customer_id);
CREATE INDEX IF NOT EXISTS idx_orders_restaurant_id ON orders (restaurant_id);
CREATE INDEX IF NOT EXISTS idx_orders_assigned_rider_id ON orders (assigned_rider_id) WHERE assigned_rider_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS order_idempotency_keys (
    customer_id UUID NOT NULL REFERENCES users(id),
    idempotency_key TEXT NOT NULL,
    request_hash TEXT NOT NULL,
    order_id UUID NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (customer_id, idempotency_key)
);

CREATE TABLE IF NOT EXISTS processed_webhook_events (
    event_id TEXT PRIMARY KEY,
    event_type TEXT NOT NULL,
    order_id UUID NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    received_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
