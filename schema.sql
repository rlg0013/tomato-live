CREATE EXTENSION IF NOT EXISTS postgis;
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
