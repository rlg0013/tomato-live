# Tomato Live

[Interactive API](https://tomato-live-staging-xlc1.onrender.com/docs) · [OpenAPI](https://tomato-live-staging-xlc1.onrender.com/openapi.yaml) · [Health](https://tomato-live-staging-xlc1.onrender.com/healthz) · [CI](https://github.com/rlg0013/tomato-live/actions)

Tomato Live assigns delivery orders to nearby riders and streams trip updates to customers. The Go HTTP API and a separate worker loop run in one process. PostgreSQL with PostGIS holds the queue, payment ledger, rider positions and trip history.

**Staging only.** The free instance may take time to wake. Use synthetic data. The evaluator can mint test identities, and the mock webhook uses a contest test key. Never use real payment or personal data here.

## Run locally

With Docker Compose and Node 22+, run these commands from the repository root in a POSIX shell.

```sh
export POSTGRES_PASSWORD=$(openssl rand -hex 24)
export JWT_SECRET=$(openssl rand -hex 32)
export WEBHOOK_SECRET=$(openssl rand -hex 24)
export ENABLE_EVAL=true
docker compose up --build -d
curl -fsS http://127.0.0.1:8080/readyz
node scripts/smoke.mjs
```

Keep the same database password when reusing the volume. Wait for readiness before running the script. The smoke client creates actors, signs payment bytes, rejects a replay and reads a delivery over SSE. Add `--timeout` to exercise real offer expiry. Set `BASE_URL` and the corresponding `WEBHOOK_SECRET` to target an authorized staging instance.

### Idle behavior

Use `/healthz` for process liveness and `/readyz` to check the actual database connection. The worker scans durable jobs at startup and sleeps until the next job is due. With no jobs, it waits for a wake signal after a READY commit. Every API process must run its own worker. This avoids continual idle queries on serverless PostgreSQL. Keep heavy benchmarks on an isolated local database.

For native Go, set `DATABASE_URL` to a PostgreSQL 17 database with PostGIS, set the signing keys above and run `go run .`. The service applies [schema.sql](schema.sql) at startup. The default port is 8080. Set `HOST=127.0.0.1` for loopback only. JWT keys must be at least 32 bytes. The actor factory is disabled unless explicitly enabled.

## Follow a delivery

1. Open `/docs` and call `POST /api/eval/actors`. Keep each returned token separate. Use Bearer authorization with the appropriate role for every subsequent request except payment.
2. Post rider coordinates every five seconds. The restaurant and customer start at the supplied near point. Riders first become eligible after a ping.
3. Create an order as the customer with a fresh Idempotency-Key and a body like `{"restaurant_id":"<uuid>","total":25000,"dropoff":{"lat":28.615,"lng":77.21}}`. This simulator accepts a quoted total in paise. It has no trusted pricing catalog.
4. Sign the timestamp, a literal dot and the exact webhook body. See [the executable example](scripts/smoke.mjs). A valid event marks the order paid. The restaurant then posts ACCEPTED followed by READY.
5. Poll rider offers and accept before expiry. The order stays READY until the assigned rider posts PICKED_UP, then DELIVERED. Customers may cancel through ACCEPTED. Restaurant and admin may cancel through READY.
6. Subscribe as the customer at any point. Reconnect with the last event ID to replay subsequent events.

```sh
curl -N -H "Authorization: Bearer $CUSTOMER_TOKEN" \
  "$BASE_URL/api/orders/$ORDER_ID/track"
```

Subscribers receive a wake after each local commit. The stream also checks for missing events every five seconds, including changes made by another replica. Each client has one buffered wake, reads up to 64 events at a time and resumes by ID. The database retains up to 128 movement events per trip plus state changes. Completion clears precise positions from trip history. An unknown cursor returns the latest snapshot.

ETA uses geodesic distance through remaining stops, a 1.25 road factor and 90 seconds at pickup. It starts at 5 m/s and blends 25% of each new speed sample into the prior estimate. Pings less than two seconds apart do not update speed. Travel speed is bounded to 2–15 m/s for estimation. After 60 seconds of silence, position and ETA are withheld. These are estimates without road or traffic data.

## Ask about an order

```sh
curl -sS "$BASE_URL/api/support/ask" -H "Authorization: Bearer $CUSTOMER_TOKEN" \
  -H 'Content-Type: application/json' \
  -d "{\"order_id\":\"$ORDER_ID\",\"question\":\"Why is my order delayed?\"}"
```

The [local classifier](intent.go) learns English status and delay intents from 26 short examples using multinomial naive Bayes. It needs no model API, credentials or network. This is a narrow classifier with fixed response templates. It does not generate free-form text.

After ownership checks, [support](support.go) invokes `get_order_snapshot` and adds `get_delay_evidence` for delay, uncertain and admin requests. Both tools read one repeatable-read snapshot. The server binds the order ID and returns tool names, an event ID and a timestamp. Questions cannot choose another customer's record or supply an answer. Admins can use the same API for per-order classification. The evaluator cannot mint admin credentials.

Possible observations include pending payment, waiting for restaurant acceptance, preparation beyond a 20-minute internal target, an empty rider search, a pending or expired offer and a stale signal. The code reports UNKNOWN when the records do not explain a delay. It cannot infer traffic, kitchen staffing or a promised arrival time. Terminal codes describe the final state.

## Design constraints

- A customer retry must not create a second order.
- A signed payment is a prerequisite for restaurant acceptance.
- Every live offer must reserve one rider slot. Each order can occupy only one slot.
- A late acceptance must fail even when the expiry worker is behind.
- A customer can see only their own deliveries.

## What enforces these constraints

| Boundary | Enforcement |
|---|---|
| [Creation and status](orders.go) | Unique customer/key and normalized request hash. READY, status event and job commit together. |
| [Webhook](payment.go) | HMAC over original bytes, five-minute timestamp tolerance, amount match, unique event and order. A late payment cannot reopen a cancellation. |
| [Worker](dispatch.go) | Claim a due job using SKIP LOCKED, then lock its order. Filter fresh points within 5 km. Prefer untried nearest riders. Reserve one numbered slot for 30 seconds. Retry empty searches after 500 ms. |
| [Concurrency](schema.sql) | Partial unique indexes constrain both live claims per order and live claims per rider slot. Acceptance checks wall time after locking. Expiry and acceptance serialize on the order. |
| [Tracking](tracking.go) | Customer ownership check, ordered event IDs, bounded reads, write deadline and reconnect cursor. |

## Reproduce the checks

Set `TEST_DATABASE_URL` to a separate disposable PostGIS database with schema creation privileges. The integration tests skip without it. CI runs them with the Go race detector.

```sh
go vet ./...
go test -race -count=1 -v ./...
node scripts/simulate.mjs --seed 11
node scripts/simulate.mjs --seed 21 --paced
node scripts/simulate.mjs --seed 22 --paced --stagger
node scripts/simulate.mjs --seed 24 --paced --saturate
psql "$DATABASE_URL" -v run="$RUN_UUID" -f scripts/audit.sql
```

Set `RUN_UUID` to the UUID from each run. Use the application database for the audit. Seeds select distinct locations and rider paths. Wait 60 seconds before reusing the same area. Use an isolated database with synthetic data. Each run uses 100 moving riders with two slots each, one stream per order and a support check every tenth order. `--concurrency` controls order and offer polling parallelism (default 16). Pings are sent every five seconds. Polls start about 500 ms apart. The simulator accelerates delivery to about 5.5 seconds after pickup. Saturation holds all slots until the 300th order is ready. Compare server-to-stream latency only with synchronized clocks. [Run results and limitations](RESULTS.md).

### Local observations · 21 December 2026

One run per scenario on Windows, Go 1.26, PostgreSQL 17 and PostGIS 3.7. API revision [db74bd7](https://github.com/rlg0013/tomato-live/tree/db74bd7). Times include the READY request and client polling. These are local measurements, not hosted throughput guarantees.

| Arrivals | Accepted by cutoff | Delivered by cutoff | All delivered | Offer p50 / p95 / p99 |
|---|---:|---:|---:|---:|
| 200 over 10 s | 192 | 78 | 16.275 s | 348 / 561 / 608 ms |
| 300 over 120 s | 300 | 286 | 126.020 s | 324 / 553 / 594 ms |

Both database audits found zero duplicate assignments, late acceptances, over-capacity intervals and unreleased slots. Peak occupancy was two per rider. The audit reconstructs reservation start from the fixed 30-second expiry interval.

### Free staging

The [Render Blueprint](render.yaml) requests one free web service in Singapore. Supply the direct Neon Free PostgreSQL 17 connection in Singapore as the secret `DATABASE_URL` with `sslmode=verify-full`. Go's pgx pool manages connections. The service applies migrations on startup, so the database role needs schema and PostGIS extension privileges. Keep the connection string and mock webhook key out of Git.

Before switching databases, run `psql -X -f scripts/preflight.sql` with the target selected through libpq environment variables. This applies the schema twice in a throwaway schema, exercises the spatial query and slot locking, then rolls back. Run a local smoke delivery against the target before deploying. After deployment, check `/readyz`, repeat the smoke test on the live URL and confirm the returned order ID in the target database.

The [Render web service](https://render.com/docs/free) can sleep and [Neon Free](https://neon.com/docs/introduction/plans) has monthly compute and transfer limits. Avoid keep-alives. Use local PostGIS for load testing.

### Remaining work

Route-aware pairing, surge policy and rate limits are pending. Later pushes do not automatically redeploy staging. Check the hosted OpenAPI version before using a new endpoint.
