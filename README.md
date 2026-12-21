# Tomato Live

Order dispatch and live tracking backend for India AI Open. Work in progress.

A Go HTTP API and an asynchronous worker share PostgreSQL with PostGIS. The API will commit a ready order and its dispatch job together. The worker will reserve rider capacity. Customers will receive updates over server-sent events.

## Design constraints

- A customer retry must not create a second order.
- A signed payment is a prerequisite for restaurant acceptance.
- Every live offer must reserve one rider slot. Each order can occupy only one slot.
- A late acceptance must fail even when the expiry worker is behind.
- A customer can see only their own deliveries.

All examples and tests use synthetic data.
