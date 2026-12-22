# Dispatch and tracking evidence

22 December 2026 · Synthetic data · Free local and CI environments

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
