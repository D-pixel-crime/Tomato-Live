ALTER TABLE riders
    ADD COLUMN IF NOT EXISTS last_seen_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_riders_active_last_seen_geo
    ON riders (last_seen_at, lat, lng)
    WHERE active = true AND last_seen_at IS NOT NULL AND lat IS NOT NULL AND lng IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_orders_rider_active
    ON orders (assigned_rider_id)
    WHERE assigned_rider_id IS NOT NULL AND status IN ('READY', 'PICKED_UP');

CREATE TABLE IF NOT EXISTS dispatch_jobs (
    id UUID PRIMARY KEY,
    order_id UUID NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    status TEXT NOT NULL CHECK (status IN ('PENDING', 'DONE', 'CANCELLED')),
    attempts INTEGER NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    available_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error TEXT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_dispatch_jobs_one_pending_per_order
    ON dispatch_jobs (order_id)
    WHERE status = 'PENDING';

CREATE INDEX IF NOT EXISTS idx_dispatch_jobs_pending_poll
    ON dispatch_jobs (available_at, created_at)
    WHERE status = 'PENDING';

CREATE TABLE IF NOT EXISTS dispatch_offers (
    id UUID PRIMARY KEY,
    order_id UUID NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    rider_id UUID NOT NULL REFERENCES riders(user_id) ON DELETE CASCADE,
    status TEXT NOT NULL CHECK (status IN ('PENDING', 'ACCEPTED', 'EXPIRED')),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL,
    responded_at TIMESTAMPTZ NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (expires_at > created_at),
    CONSTRAINT uq_dispatch_offers_order_rider UNIQUE (order_id, rider_id)
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_dispatch_offers_one_pending_per_order
    ON dispatch_offers (order_id)
    WHERE status = 'PENDING';

CREATE INDEX IF NOT EXISTS idx_dispatch_offers_rider_pending
    ON dispatch_offers (rider_id, expires_at)
    WHERE status = 'PENDING';

CREATE INDEX IF NOT EXISTS idx_dispatch_offers_pending_expiry
    ON dispatch_offers (expires_at)
    WHERE status = 'PENDING';

CREATE TABLE IF NOT EXISTS order_assignments (
    id UUID PRIMARY KEY,
    order_id UUID NOT NULL UNIQUE REFERENCES orders(id) ON DELETE CASCADE,
    rider_id UUID NOT NULL REFERENCES riders(user_id),
    offer_id UUID NOT NULL UNIQUE REFERENCES dispatch_offers(id),
    status TEXT NOT NULL CHECK (status IN ('ASSIGNED', 'PICKED_UP', 'DELIVERED')),
    assigned_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX IF NOT EXISTS idx_order_assignments_rider_active
    ON order_assignments (rider_id)
    WHERE status IN ('ASSIGNED', 'PICKED_UP');
