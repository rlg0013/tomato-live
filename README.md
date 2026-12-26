# Tomato Live

**Order dispatch and live tracking backend · India AI Open, Round 2**

[![Backend checks](https://github.com/rlg0013/tomato-live/actions/workflows/check.yml/badge.svg?branch=main)](https://github.com/rlg0013/tomato-live/actions/workflows/check.yml)
[**Live API docs**](https://tomato-live-staging-xlc1.onrender.com/docs) · [Architecture](ARCHITECTURE.md) · [OpenAPI](https://tomato-live-staging-xlc1.onrender.com/openapi.yaml) · [Readiness](https://tomato-live-staging-xlc1.onrender.com/readyz) · [Test results](RESULTS.md)

Tomato Live assigns paid orders to nearby riders and streams delivery progress to customers. A rider has 30 seconds to accept an offer. If the deadline passes, the worker tries another rider. Each pending offer reserves capacity, so concurrent orders cannot claim the same slot.

![The Go API commits READY and a job together. A background worker reserves a slot, the rider accepts, and the customer receives tracking events over SSE. PostgreSQL and PostGIS store the shared state.](docs/dispatch.svg)

In a [local run with 100 moving riders](RESULTS.md#release-measurements), **300 orders were accepted in 120 seconds**. At that point 286 had been delivered. All 300 finished in 126.03 seconds. The database audit found **zero duplicate assignments, late accepts or capacity violations**.

[Setup](#run-a-delivery) · [Test logins](#test-logins) · [Feature status](#feature-status) · [API guide](#api-guide) · [Run the tests](#run-the-tests) · [AI usage log](#ai-usage-log)

## Run a delivery

**Inspect the hosted API** at [Swagger UI](https://tomato-live-staging-xlc1.onrender.com/docs). The free instance can take time to wake. If the first request returns 502 or 503, wait for [readiness](https://tomato-live-staging-xlc1.onrender.com/readyz) to return `{"status":"ok"}` and reopen the docs. Use synthetic data only. The evaluation environment issues test identities and uses a shared mock payment key.

**Run the complete flow locally** with Docker Compose, Node.js 22+, OpenSSL and curl in a POSIX shell. The scripts use Node's built-in modules.

```sh
git clone https://github.com/rlg0013/tomato-live.git
cd tomato-live

export POSTGRES_PASSWORD=$(openssl rand -hex 24)
export JWT_SECRET=$(openssl rand -hex 32)
export WEBHOOK_SECRET=$(openssl rand -hex 24)
export ENABLE_EVAL=true
export BASE_URL=http://127.0.0.1:8080

docker compose up --build -d
curl -fsS --retry 12 --retry-delay 2 --retry-connrefused "$BASE_URL/readyz"
node scripts/smoke.mjs --timeout
```

The [smoke test](scripts/smoke.mjs) creates test identities, retries checkout, verifies payment and rejects a replay. It waits through a real offer deadline, checks the first rider's late acceptance fails, then follows the second rider through delivery. Omit `--timeout` for the shorter path.

A successful timeout run includes `Expired offer rejected and reoffered to next rider`. The final status is `DELIVERED` with a null ETA. Open [local Swagger UI](http://127.0.0.1:8080/docs) to inspect the requests.

**Environment file option.** For repeated local use, copy [`.env.example`](.env.example) to `.env` in a fresh checkout. Fill the three blank values with separate outputs from the OpenSSL commands above. Compose reads `.env` automatically. Run `node --env-file=.env scripts/smoke.mjs --timeout` to load the same values in Node. Existing shell variables take precedence. Keep `.env` private and retain the database password when reusing the volume. Run `docker compose down` to stop the services and retain the data.

## Test logins

The evaluator issues fresh, signed test identities through `POST /api/eval/actors`. No account registration, password or pre-existing session is required. In [Swagger UI](https://tomato-live-staging-xlc1.onrender.com/docs), expand that operation, select **Try it out**, use the body below and select **Execute**. The same request works locally with `ENABLE_EVAL=true`.

```json
{
  "riders": 2,
  "restaurants": 1,
  "customers": 1,
  "near": {"lat": 28.61, "lng": 77.21},
  "rider_capacity": 2
}
```

| Role | Use this response field | First action |
|---|---|---|
| Customer | `customers[0].token` | Create an order using `restaurants[0].id`. |
| Restaurant | `restaurants[0].token` | Accept the order after the signed payment succeeds. |
| Rider | `riders[0].token` | Post the `near` coordinates to the location endpoint using `riders[0].id`. |
| Second rider | `riders[1].token` | Post a nearby position to demonstrate expiry and reassignment. |

Paste the token alone into **Authorize**. Log out of Swagger's bearer authorisation and switch tokens when changing roles. For HTTP clients send `Authorization: Bearer <token>`. Tokens expire after 24 hours. Create fresh actors for another session. The factory cannot issue admin tokens. The payment webhook uses a signature, not a user login. The smoke script handles signing and role changes automatically.

## Feature status

| Requirement | Status | Verification |
|---|---|---|
| M1 · JWT roles, validation, errors and docs | Implemented | [Actor tests](api_test.go) · [OpenAPI](openapi.yaml) |
| M2 · State transitions and idempotent creation | Implemented | [Order and payment races](orders_test.go) |
| M3 · Geographic search and offline detection | Implemented | [Spatial eligibility](location_test.go) |
| M4 · Queued dispatch, expiry and capacity | Implemented | [Contention and deadlines](dispatch_test.go) · [Recovery](recovery_test.go) |
| M5 · Live tracking and ETA | Implemented with SSE | [Reconnect tests](tracking_test.go) · [Motion and retention](retention_test.go) |
| M6 · Signed payment webhook | Implemented for the mock provider | [Payment tests](orders_test.go) |
| M7 · Order support and delay classification | Implemented with a local classifier and read-only tools | [Support evidence](support_test.go) · [Model limitations](#ai-support) |
| G1 · Dispatch race integration tests | Passing on the tested release | [CI run](https://github.com/rlg0013/tomato-live/actions/runs/51616823306) |
| G2 · 200 orders and 100 moving riders | Exercised locally, plus a paced 300-order run | [Simulator](scripts/simulate.mjs) · [Results](RESULTS.md#release-measurements) |
| Bonuses · Two-order batching, surge-aware assignment and rate limiting | All three exercised on staging | [Demo](scripts/bonuses.mjs) · [Regression tests](bonus_test.go) |

The [architecture guide](ARCHITECTURE.md) covers the system diagram, data model, transaction boundaries, recovery paths and design trade-offs.

## API guide

Create test actors through `POST /api/eval/actors` with `ENABLE_EVAL=true`. Use each returned token as `Authorization: Bearer <token>` for that actor. The [authentication layer](auth.go) verifies JWT signatures, issuer, audience and expiry. Handlers check role and ownership. The factory cannot mint admins.

| Caller | Endpoint | Behaviour |
|---|---|---|
| Customer | `POST /api/orders` | Supply an `Idempotency-Key`, restaurant ID, total in integer paise and optional drop-off. |
| Payment provider | `POST /api/payments/webhook` | Sign the timestamp and exact body with the mock provider key. |
| Restaurant | `POST /api/orders/{id}/status` | Accept a paid order and mark it ready for dispatch. |
| Rider | `POST /api/riders/{id}/location` | Send coordinates every five seconds. An optional sequence rejects older updates. |
| Rider | `GET /api/riders/{id}/offers` | List unexpired offers for this rider. |
| Rider | `POST /api/riders/{id}/offers/{offerId}/accept` | Convert a valid reservation into an assignment. |
| Rider | `GET /api/riders/{id}/route` | Read the versioned list of remaining stops. |
| Rider | `POST /api/orders/{id}/status` | Confirm pickup and delivery of an assigned order. |
| Authorised actor | `GET /api/orders/{id}` | Read the current order. |
| Customer | `GET /api/orders/{id}/track` | Open an authenticated Server-Sent Events stream. |
| Customer or admin | `POST /api/support/ask` | Retrieve an evidence-based status or delay explanation. |

### Order lifecycle

```text
PLACED → ACCEPTED → READY → PICKED_UP → DELIVERED
```

The **restaurant** accepts a paid order. The **rider** accepts a pickup offer. The order stays `READY` while the assigned rider travels to the restaurant. Customers may cancel through `ACCEPTED`. Restaurants and admins may cancel through `READY`.

<details>
<summary>Example requests, signing rules and error handling</summary>

Use the [test logins](#test-logins) above and the [OpenAPI schema](openapi.yaml) for request and response types.

Riders become eligible after their first location ping. Set `CUSTOMER_TOKEN` and `RESTAURANT_ID` from the actor response. Use a fresh key for each logical checkout and reuse the original key for retries.

```sh
curl -sS "$BASE_URL/api/orders" \
  -H "Authorization: Bearer $CUSTOMER_TOKEN" \
  -H "Idempotency-Key: checkout-001" \
  -H "Content-Type: application/json" \
  -d "{\"restaurant_id\":\"$RESTAURANT_ID\",\"total\":25000,\"dropoff\":{\"lat\":28.615,\"lng\":77.21}}"
```

The simulator accepts a quoted total of 25,000 paise (₹250). A production checkout would calculate prices from a trusted catalogue.

The [webhook verifier](payment.go) expects `X-Signature: t=<unix seconds>,v1=<hex digest>`. Compute HMAC-SHA256 over the timestamp text, a literal dot and the untouched JSON bytes. The handler checks a five-minute tolerance, the amount and the event type. Unique event and order IDs prevent duplicate payment effects. A late payment cannot revive a cancelled order. See the [executable signing example](scripts/smoke.mjs).

Errors carry `error.code`, `error.message` and `error.request_id`. Expect 400 for invalid input, 401 for invalid credentials or signatures, 403 for forbidden access, 404 for missing records, 409 for state conflicts and 429 for rate limits.

</details>

## Dispatch safety

The [Go HTTP server](main.go) and [dispatch worker](dispatch.go) run in one process. PostgreSQL holds the queue. The HTTP handler commits the `READY` transition, tracking event and dispatch job together, then wakes the worker. A restart scans committed jobs even if the wake was lost.

| Failure case | Protection | Evidence |
|---|---|---|
| Concurrent checkout retries | A unique customer/key pair and a hash of the parsed payload return one order ID. Changed input with the same key returns 409. | [Order races](orders_test.go) |
| Workers choose the same order or slot | Workers claim due jobs and numbered slots with `FOR UPDATE SKIP LOCKED`. Partial unique indexes enforce one active claim per order, one per slot and one historical winner per order. | [Schema](schema.sql) · [Contention](dispatch_test.go) |
| Acceptance starts at second 29 but waits until second 31 | The write requires `expires_at > clock_timestamp()` after locking. A late first acceptance fails even if cleanup has stalled. | [Deadline test](dispatch_test.go) |
| Worker crashes or cancellation races with acceptance | Transactions roll back incomplete changes. Committed reservations retain their deadlines. Cancellation releases active claims. | [Recovery tests](recovery_test.go) |
| GPS updates arrive late or stop | A sequence check rejects stale pings. Search and acceptance require a location less than 60 seconds old. | [Spatial tests](location_test.go) |

The worker searches within 5 km of the restaurant using PostGIS `ST_DWithin` and a GiST index. It prefers untried eligible riders, then ranks by distance. An empty search normally retries after 500 ms. Due jobs use queue age to break ties.

### Route batching, surge and rate limits

Run `node scripts/bonuses.mjs` in the same shell as the local smoke test. For an immediate repeat, change `DEMO_LNG` by at least 0.25 degrees to avoid riders still active at the previous coordinates.

| Feature | Implementation | What the [demo](scripts/bonuses.mjs) checks |
|---|---|---|
| [Two-order routing](route.go) | Evaluate up to six legal stop sequences. Choose the shortest that adds at most 180 estimated seconds to each solo trip at admission. | A four-stop pair changes one ETA from 924 to 1,014 seconds. An opposite-direction drop goes to a farther rider. |
| [Surge-aware dispatch](dispatch.go) | Compare waiting orders without offers to fresh free slots within 5 km. Sustained shortage expands the radius to 7.5 km at 2 seconds and 10 km at 5 seconds. | A rider about 6.1 km away receives an offer only after expansion. |
| [Shared rate limits](limit.go) | Atomic PostgreSQL counters per identity and operation, in fixed minute windows. | A noisy customer gets 429 with `Retry-After`. Another customer and a separate operation still work. |

<details>
<summary>Routing decisions, recovery and limits</summary>

The planner caps simultaneous trips at two, even for larger configured capacities. Pickup must precede drop-off. Stop order is advisory. A pickup confirmed after the last GPS fix anchors planning at the restaurant without fabricating a position. A changed sequence increments the route version and both customers receive revised estimates without seeing each other's stops.

A new ping can invalidate a proposed pair before acceptance. Under the rider lock, the server rechecks the route. On `409 route_incompatible` it releases the reservation and requeues the order atomically. Refresh the rider's offers. Already accepted trips continue even if later delays exceed the estimate. See [regression tests](bonus_test.go).

When demand equals supply, the shortage timer is preserved. Surplus resets it. Rate budgets per minute are 30 for support, 600 per other authenticated operation, 30 for actor creation and 3,000 for payments. Public endpoints use the immediate peer address, so clients behind a shared proxy may share a budget. The limiter adds one database write per counted request and permits bursts across minute boundaries.

</details>

## Live tracking

Set `ORDER_ID` to the ID returned by checkout. Subscribe with the owning customer's token.

```sh
curl -N -H "Authorization: Bearer $CUSTOMER_TOKEN" \
  "$BASE_URL/api/orders/$ORDER_ID/track"
```

The [SSE handler](tracking.go) sends the latest snapshot and subsequent committed events. Reconnect with `Last-Event-ID` to resume. An unavailable cursor falls back to the current snapshot. Local commits wake subscribers. A five-second database check catches missed notifications and changes from other processes. Heartbeats run every 15 seconds.

ETA uses remaining distance, a 1.25 road factor and 90 seconds per remaining pickup. Initial speed is 5 m/s. Each new sample contributes 25% of the smoothed speed, bounded to 2–15 m/s for estimation. Pings less than two seconds apart do not update speed. There is no live traffic feed.

After 60 seconds of silence the server withholds position and ETA. Each order retains up to 128 movement events plus state changes. Completion clears precise positions from trip history. See [stream tests](tracking_test.go) and [retention tests](retention_test.go).

## AI support

**“Why is my order delayed?”** Here is an excerpt from a live response while a rider was considering an offer.

```json
{
  "status": "READY",
  "answer": "Your food is ready and waiting for a rider. A rider has an offer but has not accepted yet.",
  "intent": "delay",
  "tool_calls": ["get_order_snapshot", "get_delay_evidence"],
  "delay_reason": "OFFER_PENDING",
  "eta_seconds": null
}
```

The [local multinomial Naive Bayes classifier](intent.go) learns status and delay intents from 26 short English examples. [Support](support.go) verifies ownership, binds the order ID and calls `get_order_snapshot`. Delay, uncertain and admin requests also call `get_delay_evidence`. Both tools read one consistent, read-only database snapshot.

Server-side templates report the evidence, event ID and timestamp. An expired offer, stale GPS or preparation beyond the internal 20-minute target can explain a delay. If the records establish no cause, the response reports `UNKNOWN`. The classifier has limited language coverage and requires no external model service. [Support tests](support_test.go) check ownership and unsupported claims about traffic.

## Run the tests

The [CI workflow](.github/workflows/check.yml) runs static checks, Go race tests, a Docker build, real offer expiry, bonus checks and an audited 300-order simulation. For local Go tests, set `TEST_DATABASE_URL` to a **separate** PostgreSQL database with PostGIS and schema creation privileges. Integration tests skip when it is unset.

```sh
go vet ./...
go test -race -count=1 -v ./...
```

Run the simulator against an isolated local instance. Keep the same shell variables from [local setup](#run-a-delivery). The final command audits the application database inside Compose. Replace the placeholder with the UUID printed after `Run` for the scenario you want to check.

```sh
node scripts/simulate.mjs --seed 81
node scripts/simulate.mjs --seed 82 --paced
node scripts/simulate.mjs --seed 66 --paced --saturate

RUN_UUID='<run-uuid>'
docker compose exec -T db psql -U postgres -d tomato -X -v ON_ERROR_STOP=1 \
  -v run="$RUN_UUID" < scripts/audit.sql
```

See [measurements and audit interpretation](RESULTS.md) for cutoff counts, latency percentiles, saturation behaviour and timing limitations.

<details>
<summary>Native Go setup and deployment notes</summary>

Use the Go version in [go.mod](go.mod) and PostgreSQL 17 with PostGIS. Set `DATABASE_URL`, a `JWT_SECRET` of at least 32 bytes, and a separate `WEBHOOK_SECRET`. Set `HOST=127.0.0.1` for local use. Run `go run .` on the default port 8080. The test actor factory is disabled until `ENABLE_EVAL=true`. Never commit credentials.

The [Render Blueprint](render.yaml) defines a Docker web service in Singapore with manual deployments. Staging uses Neon PostgreSQL in Singapore over TLS with `sslmode=verify-full`. The pgx pool manages connections. The application applies [schema.sql](schema.sql) at startup.

Before switching databases, select the target through libpq environment variables and run `psql -X -f scripts/preflight.sql`. The [preflight](scripts/preflight.sql) applies the schema twice in a throwaway schema, exercises spatial queries and slot locking, then rolls back. Smoke-test the target before deploying and confirm delivery afterward.

`/healthz` checks process liveness. `/readyz` checks database connectivity. Each API process runs its own worker. An idle worker waits for a READY signal or the next scheduled job, limiting queries while the queue is empty. [Render Free](https://render.com/docs/free) can sleep and [Neon Free](https://neon.com/docs/introduction/plans) has compute and transfer limits. Keep load tests local.

</details>

## AI usage log

OpenAI Codex assisted throughout development, including architecture research, implementation, debugging, test execution, deployment and documentation. The project constraints included the supplied API contract, synthetic evaluation data and a zero-cost hosting budget. The table records the work and how it was checked.

| Date (2026) | Work assisted by Codex | Verification and changes |
|---|---|---|
| 21 Dec | Designed the Go service and PostGIS schema. Implemented JWT roles, order transitions, payment verification, queued dispatch and SSE. Configured Render and Neon. | Tested checkout retries, signed webhook replay, competing reservations and a complete synthetic delivery. [Database preflight](scripts/preflight.sql) checked schema installation and spatial operations. |
| 22 Dec | Implemented the local intent classifier and read-only order tools. Built the moving-rider simulator, recovery tests and history audit. | [Support tests](support_test.go) check ownership and unsupported delay claims. A failed saturation run exposed a simulator bug that kept moving the release deadline. The [corrected run](RESULTS.md#what-the-numbers-mean) drained all orders. |
| 24 Dec | Implemented batching, surge-aware search and shared request budgets. Investigated route conflicts and tracking latency. | A confirmed pickup could be newer than GPS. The planner now accounts for that ordering. A genuinely incompatible route releases and requeues the offer. [Regression tests](bonus_test.go) cover both cases. The simulator now excludes repeated GPS timestamps from movement latency. |
| 25–26 Dec | Checked the deployed workflow and prepared the architecture, setup and test documentation. | Compared hosted OpenAPI with the repository, opened Swagger without a prior session and exercised signed payment, expiry, reassignment, support and SSE delivery through the [smoke client](scripts/smoke.mjs). |

**Runtime AI.** The application uses the [local intent model](intent.go) and [server-controlled tools](support.go) described in [AI support](#ai-support). It makes no external LLM calls. The model classifies the question. Database records determine the reported status and delay evidence.
