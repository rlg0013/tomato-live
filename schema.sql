CREATE EXTENSION IF NOT EXISTS postgis;
CREATE TABLE IF NOT EXISTS request_buckets (
 principal text NOT NULL, route text NOT NULL, window_start timestamptz NOT NULL,
 hits integer NOT NULL, PRIMARY KEY(principal,route)
);
CREATE TABLE IF NOT EXISTS actors (
 id uuid PRIMARY KEY,
 role text NOT NULL CHECK (role IN ('customer','restaurant','rider','admin')),
 point geography(Point,4326) NOT NULL,
 capacity smallint NOT NULL DEFAULT 0,
 CHECK ((role='rider' AND capacity BETWEEN 1 AND 20) OR (role<>'rider' AND capacity=0))
);
CREATE TABLE IF NOT EXISTS orders (
 id uuid PRIMARY KEY,
 customer_id uuid NOT NULL REFERENCES actors,
 restaurant_id uuid NOT NULL REFERENCES actors,
 idem_key text NOT NULL,
 request_hash bytea NOT NULL,
 total bigint NOT NULL CHECK (total>0),
 destination geography(Point,4326) NOT NULL,
 status text NOT NULL DEFAULT 'PLACED' CHECK(status IN ('PLACED','ACCEPTED','READY','PICKED_UP','DELIVERED','CANCELLED')),
 paid boolean NOT NULL DEFAULT false,
 rider_id uuid REFERENCES actors,
 created_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 UNIQUE(customer_id,idem_key),
 CHECK(status IN ('PLACED','CANCELLED') OR paid),
 CHECK(status NOT IN ('PICKED_UP','DELIVERED') OR rider_id IS NOT NULL)
);
CREATE TABLE IF NOT EXISTS payments (
 event_id text PRIMARY KEY,
 order_id uuid UNIQUE NOT NULL REFERENCES orders,
 amount bigint NOT NULL CHECK (amount>0),
 paid_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE TABLE IF NOT EXISTS order_events (
 id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
 order_id uuid NOT NULL REFERENCES orders,
 status text NOT NULL,
 at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS events_by_order ON order_events(order_id,id);
CREATE TABLE IF NOT EXISTS dispatch_jobs (
 order_id uuid PRIMARY KEY REFERENCES orders,
 due_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS jobs_due ON dispatch_jobs(due_at);
ALTER TABLE dispatch_jobs ADD COLUMN IF NOT EXISTS last_empty_at timestamptz;
CREATE TABLE IF NOT EXISTS locations (
 rider_id uuid PRIMARY KEY REFERENCES actors,
 point geography(Point,4326) NOT NULL,
 seen_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 seq bigint
);
CREATE INDEX IF NOT EXISTS rider_geo ON locations USING gist(point);
CREATE TABLE IF NOT EXISTS slots (
 rider_id uuid REFERENCES actors,
 num smallint NOT NULL,
 PRIMARY KEY(rider_id,num)
);
INSERT INTO slots SELECT a.id,n FROM actors a,generate_series(1,a.capacity) n
 WHERE a.role='rider' ON CONFLICT DO NOTHING;
CREATE TABLE IF NOT EXISTS offers (
 id uuid PRIMARY KEY,
 order_id uuid NOT NULL REFERENCES orders,
 rider_id uuid NOT NULL,
 slot smallint NOT NULL,
 state text NOT NULL DEFAULT 'pending' CHECK(state IN ('pending','assigned','expired','released')),
 expires_at timestamptz NOT NULL DEFAULT clock_timestamp()+interval '30 seconds',
 accepted_at timestamptz,
 released_at timestamptz,
 FOREIGN KEY(rider_id,slot) REFERENCES slots
);
CREATE UNIQUE INDEX IF NOT EXISTS unique_claim ON offers(order_id) WHERE state IN ('pending','assigned');
CREATE UNIQUE INDEX IF NOT EXISTS occupied ON offers(rider_id,slot) WHERE state IN ('pending','assigned');
CREATE UNIQUE INDEX IF NOT EXISTS won_once ON offers(order_id) WHERE accepted_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS attempts ON offers(order_id,rider_id,expires_at);
ALTER TABLE order_events ADD COLUMN IF NOT EXISTS position geography(Point,4326);
ALTER TABLE order_events ADD COLUMN IF NOT EXISTS observed_at timestamptz;
ALTER TABLE order_events ADD COLUMN IF NOT EXISTS metres double precision;
CREATE INDEX IF NOT EXISTS active_trips ON orders(rider_id) WHERE status IN ('READY','PICKED_UP');
ALTER TABLE locations ADD COLUMN IF NOT EXISTS speed_mps double precision;
ALTER TABLE order_events ADD COLUMN IF NOT EXISTS speed_mps double precision;
ALTER TABLE order_events ADD COLUMN IF NOT EXISTS movement boolean NOT NULL DEFAULT false;

ALTER TABLE dispatch_jobs ADD COLUMN IF NOT EXISTS queued_at timestamptz NOT NULL DEFAULT statement_timestamp();
ALTER TABLE dispatch_jobs ADD COLUMN IF NOT EXISTS shortage_since timestamptz;
ALTER TABLE offers ADD COLUMN IF NOT EXISTS radius_m int NOT NULL DEFAULT 5000;
ALTER TABLE order_events ADD COLUMN IF NOT EXISTS extra_dwell int NOT NULL DEFAULT 0;
CREATE TABLE IF NOT EXISTS rider_routes (
 rider_id uuid PRIMARY KEY REFERENCES actors,
 version bigint NOT NULL,
 stops jsonb NOT NULL
);
