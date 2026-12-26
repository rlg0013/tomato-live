# Tomato Live architecture

[Setup and test identities](README.md#run-a-delivery) · [OpenAPI contract](openapi.yaml) · [Database schema](schema.sql) · [Measured results](RESULTS.md)

Tomato Live runs a Go HTTP server and a dispatch worker in one deployable process. PostgreSQL stores both the order and the work needed to assign it. The restaurant can close its connection after the READY transaction commits. The worker can still find the job after a restart.

## System diagram

```mermaid
flowchart TB
    C[Customer] -->|Checkout and questions| API
    R[Restaurant] -->|Order status| API
    P[Mock payment provider] -->|Signed webhook| API
    D[Rider] -->|GPS, offers and acceptance| API
    subgraph Service[Go service]
        API[HTTP handlers]
        AI[Intent classifier and read-only tools]
        W[Dispatch worker]
        S[SSE gateway]
        API --> AI
        API -. Wake after READY commit .-> W
        API -. Wake after tracking commit .-> S
    end
    API -->|Transactional writes and reads| DB
    W -->|Claim due jobs and reserve slots| DB
    AI -->|Read one consistent snapshot| DB
    DB[(PostgreSQL with PostGIS)] -->|Committed events| S
    S -->|Status, position and ETA| C
```

The dotted arrows are in-memory notifications. A notification can be lost without losing the committed data. The worker scans the queue at startup. Streams also check for new records every five seconds. Riders retrieve offers by polling their own endpoint.

| Boundary | Responsibility | Implementation |
|---|---|---|
| HTTP | Decode input, verify identity and ownership, enforce budgets, return consistent errors | [main.go](main.go), [auth.go](auth.go), [limit.go](limit.go) |
| Checkout | Deduplicate creation, verify provider events and enforce legal transitions | [orders.go](orders.go), [payment.go](payment.go) |
| Dispatch | Ingest GPS, claim jobs, reserve slots, expire offers and handle acceptance | [dispatch.go](dispatch.go) |
| Routing and tracking | Plan up to two trips, record estimates, replay events and close terminal streams | [route.go](route.go), [tracking.go](tracking.go) |
| Support | Classify questions and retrieve authorised order evidence | [intent.go](intent.go), [support.go](support.go) |

## Data model

The [schema](schema.sql) defines ten tables. UUIDs identify actors, orders and offers. Geographic coordinates use WGS84 `geography(Point,4326)`, and amounts use integer paise.

| Table | Key and relationships | Purpose |
|---|---|---|
| `actors` | `id`, referenced by orders, locations and slots | Customer, restaurant, rider and admin identities. Riders have a configured capacity. |
| `orders` | `id`, unique `(customer_id, idem_key)` | Customer, restaurant, optional assigned rider, destination, request hash, total, payment flag and current status. |
| `payments` | `event_id`, unique `order_id` | At most one successful payment record per order. |
| `dispatch_jobs` | `order_id` references orders | At most one scheduled job per order. Stores due time, enqueue time, last empty search and shortage start. |
| `locations` | `rider_id` references actors | Latest point, server receipt time, optional sequence and smoothed speed. A GiST index supports spatial searches. |
| `slots` | `(rider_id, num)` | One row per unit of carrying capacity. |
| `offers` | `id`, references an order and `(rider_id, slot)` | Reservation history, search radius, expiry, acceptance and release timestamps. |
| `rider_routes` | `rider_id` references actors | Current ordered stops as JSON and a version that changes with the sequence. |
| `order_events` | Generated `id`, indexed by `(order_id, id)` | Committed status and tracking snapshots for replay and support. |
| `request_buckets` | `(principal, route)` | Shared per-minute request counters across processes. |

An order can have many historical offers. Three partial unique indexes govern which ones may coexist.

| Index | Rule |
|---|---|
| `unique_claim` | At most one pending or assigned offer per order. |
| `occupied` | At most one pending or assigned offer per physical rider slot. |
| `won_once` | At most one offer with an acceptance timestamp per order, including released offers. |

## From checkout to delivery

1. **Create.** A customer supplies an `Idempotency-Key`. Concurrent requests compete on the customer/key constraint. A matching request hash returns the original order ID. Different input with the same key returns 409.
2. **Pay.** The provider signs the timestamp, a dot and the exact body bytes using HMAC-SHA256. The handler checks the signature, five-minute tolerance, event type and order amount. It records the payment and updates the paid flag together. A replay cannot create a second payment. A late payment cannot reopen a cancelled order.
3. **Prepare.** The restaurant moves a paid order from `PLACED` to `ACCEPTED` and then `READY`. READY, its tracking event and the job insert share one transaction. Only the background worker performs rider selection.
4. **Reserve.** The worker selects a due job in due-time and queue-age order using `FOR UPDATE SKIP LOCKED`. It locks the order, discards obsolete work, expires overdue reservations and searches for eligible riders. A new offer holds one slot for 30 seconds. The next job check is due at expiry or, if no offer exists, after 500 ms.
5. **Accept.** The rider accepts an existing reservation. The server updates the offer, order, route and affected tracking records in one transaction. The order stays `READY` until collection.
6. **Complete.** Only the assigned rider can progress through `PICKED_UP` and `DELIVERED`. Customers can cancel through `ACCEPTED`, restaurants and admins through `READY`. Terminal transitions release claims and clear precise tracking positions from the order history. A later worker check removes obsolete jobs.

### What happens under contention?

Dispatch locks the job and order, selects a free numbered slot with `SKIP LOCKED`, then locks the rider to check compatibility. Acceptance locks the job if present, order, offer and rider. The slot is already reserved. Rider locking serialises cross-order route changes. The unique indexes reject conflicting writes even if a candidate search saw stale availability.

**Deadline example.** An acceptance starts at second 29 and waits for a lock until second 31. The conditional write requires a pending offer with `expires_at > clock_timestamp()` and a fresh rider. The first acceptance fails even if the worker has not cleaned up the expired offer. A retry of an already assigned offer by the same rider can return the existing assignment.

**Route changes.** A GPS update between reservation and acceptance can invalidate a pair. The handler rolls back the attempted assignment to a savepoint, releases the reservation and makes the job due immediately in the outer transaction. The client gets `409 route_incompatible` after commit. [Concurrency tests](dispatch_test.go) and [route tests](bonus_test.go) exercise both cases.

## Location, matching and ETA

- **Freshness.** Riders ping every five seconds. An upsert maintains one latest location. Older sequence numbers cannot refresh availability. Search and acceptance exclude signals aged 60 seconds or more.
- **Selection.** `ST_DWithin` filters the radius. The worker prefers untried riders and orders candidates by distance, with deterministic tie breakers. If all have been tried, the oldest attempt gets priority. A locked slot or incompatible route may cause a farther candidate to win.
- **Shortage.** Compare unassigned READY orders without pending offers to fresh free slots within 5 km of the restaurant. Sustained excess demand expands that job's radius to 7.5 km after two seconds and 10 km after five. Equal supply preserves the timer. Surplus clears it.
- **Batching.** Enumerate up to six legal sequences for two trips, with pickup before drop-off. Choose the shortest eligible sequence. At admission, neither customer's estimate may exceed their solo estimate by more than 180 seconds. This bound does not guarantee arrival time after later movement.
- **Estimate.** Multiply remaining spherical distance by 1.25, divide by smoothed speed and add 90 seconds per remaining pickup. Speed starts at 5 m/s and is bounded to 2–15 m/s for ETA. Each eligible new speed sample gets 25% weight. A pickup newer than GPS anchors planning at the restaurant without manufacturing a GPS observation.

## Streaming and AI support

The SSE gateway authenticates the owning customer and subscribes before reading events. A known `Last-Event-ID` resumes replay. An unknown cursor returns the latest snapshot. A buffered wake coalesces notifications, and reads load up to 64 events at a time. Heartbeats run every 15 seconds. The stream ends on terminal state, disconnect or token expiry. Each trip retains up to 128 movement events plus status events. Stale signals suppress position and ETA.

For `POST /api/support/ask`, ownership checks bind the tools to a permitted order. The local multinomial Naive Bayes classifier routes English questions using 26 short examples. Application code invokes `get_order_snapshot` and adds `get_delay_evidence` for delay, uncertain or admin requests. Both tools share a read-only repeatable-read transaction so a concurrent pickup cannot produce contradictory facts. Templates report the evidence, event ID and timestamp. A missing explanation yields `UNKNOWN`. Customer text cannot supply a status or authorise another order.

## Design trade-offs

| Decision | Benefit | Cost or limit |
|---|---|---|
| One Go service and PostgreSQL queue | Atomic READY and job creation, simple deployment and restart recovery | A database outage affects API and worker together. Each API process runs a worker. |
| Reserve at offer time | Prevents overbooking before acceptance | An unresponsive rider ties up capacity until expiry cleanup. |
| PostGIS for search and location writes | Shared durable data and indexed radius queries | GPS updates, tracking history and rate counters compete for database writes. |
| SSE with database replay | One-way customer updates survive reconnection | Persistent connections consume resources. Cross-process updates may wait for the five-second poll. |
| Two-trip enumeration and approximate ETA | Small, deterministic search that can be tested exhaustively | At most two simultaneous trips even if configured capacity is higher. No road network or traffic feed. |
| Local classifier and fixed templates | Auditable answers with no external inference dependency | Limited language coverage. Unfamiliar phrasing can select the wrong intent. |
| Fixed-window database throttling | Shared budgets across instances | One write per counted request and possible bursts across minute boundaries. |

## Deployment and operating limits

[Compose](compose.yaml) starts the API and local PostGIS. The [Render service](render.yaml) runs the same Docker application with an external Neon database in Singapore. The service applies the schema under a transaction-level advisory lock on startup. Credentials come from the environment. The [example configuration](.env.example) contains no keys. The actor factory and shared webhook test key are for isolated synthetic evaluation only.

`/healthz` checks the process. `/readyz` checks database connectivity. Idle workers wait for a signal or the next due job. Free hosting can sleep and return transient errors while waking. After a restart, the worker scans committed work. [Recovery tests](recovery_test.go) cover interrupted transactions, replay and cancellation races.

At five-second intervals, 100 riders average 20 GPS requests per second before tracking and counter writes. At 10,000 riders the arithmetic is 2,000 per second, which has not been tested end to end. Before splitting out a location store or tracking gateway, measure database write latency, connection use, oldest due job, lock waits and event lag. The [benchmark report](RESULTS.md#release-measurements) separates local results from hosted checks and includes a saturation run with 100 waiting orders.
