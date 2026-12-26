# Dispatch and tracking evidence

[Back to Tomato Live](README.md) · [Simulator](scripts/simulate.mjs) · [SQL audit](scripts/audit.sql) · [Tagged CI run](https://github.com/rlg0013/tomato-live/actions/runs/51616823306)

## Release measurements

24 December 2026 · Windows · Local PostgreSQL 17 with PostGIS · Synthetic orders

Each run used 100 moving riders with two slots each, a GPS ping every five seconds and one authenticated tracking stream per order. The simulator accelerates delivery to about 5.5 seconds after pickup. Hosted checks used smaller examples.

| Seed | Arrival window | Accepted at cutoff | Delivered at cutoff | All delivered | Offer p95 | Movement to stream p95 |
|---|---|---:|---:|---:|---:|---:|
| 81 | 200 in 10 s | 193 | 81 | 16.238 s | 512 ms | 60 ms |
| 82 | 300 in 120 s | 300 | 286 | 126.030 s | 517 ms | 35 ms |
| 79 | 300 in 120 s | 299 | 285 | 126.614 s | 514 ms | 72 ms |
| 66 | 300 in 120 s, pickups held | 200 | 0 | 132.803 s | 40.162 s | 52 ms |

Seeds 79, 81 and 82 used [98c384a](https://github.com/rlg0013/tomato-live/tree/98c384a). The capacity hold used [5a4537e](https://github.com/rlg0013/tomato-live/tree/5a4537e). The second paced run shows normal run-to-run variation. These results describe individual trials.

**Seed 82.** The 304 observed offers include four withdrawals after movement invalidated a proposed route. Each order eventually had one winner. The READY request to observed offer took 292 / 517 / 781 ms at p50 / p95 / p99, including polling. The 2,600 GPS requests had a 60 ms p95. The 35 ms tracking p95 covers 337 new GPS observations after pickup. ETA refreshes reusing a timestamp are excluded. All 300 streams completed.

**Seed 66.** Holding pickups filled 200 slots and left 100 orders waiting. Releasing the hold let all 300 finish. The longer offer latency includes waiting for capacity. This run overlapped another synthetic workload in a separate zone.

### Audit output

The audit counts active reservations as well as assignments when reconstructing occupancy. It infers reservation start from the 30-second offer deadline. Use isolated actors and the original deadlines. The [local run instructions](README.md#run-the-tests) show how to select a cohort using its run UUID.

| Seed | Orders | Delivered | Winners | Duplicate wins | Late | Peak slots per rider | Over capacity | Open slots |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 81 | 200 | 200 | 200 | 0 | 0 | 2 | 0 | 0 |
| 82 | 300 | 300 | 300 | 0 | 0 | 2 | 0 | 0 |

## Earlier development runs

22 December 2026 · Synthetic data · Local and CI environments

The standard scenario creates 300 orders over 120 seconds with 100 moving riders and capacity two. A separate saturation scenario intentionally prevents delivery until the last order is ready. Each order has its own authenticated stream. Every tenth order gets a delay question. One worker runs in the API process.

| Scenario and seed | Orders | Accepted by cutoff | Delivered by cutoff | All delivered | Observed offer p50 / p95 / p99 (ms) | Peak streams |
|---|---:|---:|---:|---:|---:|---:|
| Local burst, 11 (10 s) | 200 | 194 | 79 | 16.451 s | 358 / 541 / 608 | 126 |
| Local synchronized, 21 | 300 | 300 | 286 | 125.808 s | 295 / 503 / 552 | 17 |
| Local staggered, 22 | 300 | 300 | 286 | 125.820 s | 314 / 499 / 515 | 17 |
| Local capacity hold, 24 | 300 | 200 | 0 | 132.869 s | 818 / 39,993 / 44,724 | 300 |
| [Linux Docker, 41](https://github.com/rlg0013/tomato-live/actions/runs/51046603387) | 300 | 300 | 285 | 126.399 s | 268 / 480 / 498 | 17 |

| Seed | Location requests | Ping p95 (ms) | Movement samples | Database observation to stream p95 (ms) |
|---|---:|---:|---:|---:|
| 11 | 400 | 182 | 223 | 169 |
| 21 | 2,600 | 151 | 340 | 68 |
| 22 | 2,517 | 22 | 327 | 22 |
| 24 | 2,700 | 162 | 3,581 | 96 |
| 41 | 2,600 | 74 | 356 | 46 |

All five completed runs closed every stream after delivery. Each [SQL history audit](scripts/audit.sql) counted one accepted offer per order, peak occupancy two and zero duplicate assignments, late acceptances, capacity violations or outstanding slots. The audit reconstructs reservation start using the fixed 30-second expiry interval. It assumes isolated riders and unchanged deadlines.

## What the numbers mean

- Each offer sample starts before the READY API call and ends at the client's first observation when polling. It includes the HTTP request, database work, worker scheduling and polling interval. The saturation row includes time spent waiting for supply.
- The stream metric measures database observation to client receipt for movement after pickup. It excludes the first pickup event and requires synchronized clocks. A movement may generate samples for two orders. The separate ping metric includes request round trip.
- The 10-second burst starts each order through the normal API, including signed payment. In the standard scenarios every 5-second interval includes one ping per rider. The staggered scenario spreads the periodic pings over each interval. Delivery takes an accelerated 5.5 seconds plus polling. This does not reproduce real trip duration or road routing.
- The local API ran on Windows with PostgreSQL 17 and PostGIS 3.7. The packaged CI run used Linux and the PostGIS 17-3.5 image. Measurements cover the server code introduced by [32bf92a](https://github.com/rlg0013/tomato-live/commit/32bf92a). Local runs shared the development machine with other work. Seed 24 overlapped recovery of an earlier fixture in a different zone. The table is evidence from individual trials, not a capacity guarantee for Render.
- Seed 23 initially failed in the simulator. Its poll loop kept postponing the release deadline after all slots filled. The stream timeout ended that run. The fixture was drained separately through the local API and excluded. The corrected simulator releases exactly once and assigns ordinary completion deadlines to subsequent trips. Seed 24 demonstrated that the remaining 100 orders progressed after slot reuse.
- A separate [spatial lookup](scripts/geo-plan.sql) on a temporary 10,000-point grid used a GiST bitmap index scan, returning 115 candidates before exact distance and freshness filtering left 48. One local execution took 29.666 ms. This is a spatial query experiment, not a 10,000-rider end-to-end benchmark.

## Replay

Use the clean local database instructions in [README](README.md). Set the seed, save the printed run UUID and audit using the same database. The CLI accepts `--concurrency` for order placement and rider polling. The checked-in CI workflow also runs the real 30-second expiry scenario and verifies all audit columns.

~~~sh
node scripts/smoke.mjs --timeout
node scripts/simulate.mjs --seed 11
node scripts/simulate.mjs --seed 21 --paced
node scripts/simulate.mjs --seed 22 --paced --stagger
node scripts/simulate.mjs --seed 24 --paced --saturate
psql "$DATABASE_URL" -X -v run="$RUN_UUID" -f scripts/audit.sql
psql "$TEST_DATABASE_URL" -X -f scripts/geo-plan.sql
~~~

## Failure and privacy checks

[Worker tests](recovery_test.go) interrupt a transaction after the offer insert, then replay a committed job, race cancellation with acceptance and contend for one or two slots. [Tracking tests](tracking_test.go) check replay, signal loss, movement recovery and terminal privacy. [Support tests](support_test.go) check ownership, an unsupported claim about traffic, missing evidence, pending offers and a stale rider. A versioned support answer reports the database snapshot at the time of the query.
