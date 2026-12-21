-- Run with psql -v run=<UUID from simulate.mjs> -f scripts/audit.sql.
-- Occupancy includes pending reservations. A late cleanup counts until release.
WITH cohort AS (
  SELECT id,status FROM orders WHERE idem_key LIKE :'run' || '-%'
), history AS (
  SELECT f.*,a.capacity
  FROM offers f JOIN cohort c ON c.id=f.order_id JOIN actors a ON a.id=f.rider_id
), edges AS (
  SELECT rider_id,capacity,expires_at-interval '30 seconds' AS at,1 AS delta FROM history
  UNION ALL
  SELECT rider_id,capacity,released_at,-1 FROM history WHERE released_at IS NOT NULL
), occupancy AS (
  SELECT capacity,sum(delta) OVER (PARTITION BY rider_id ORDER BY at,delta) AS slots FROM edges
)
SELECT (SELECT count(*) FROM cohort) AS orders,
       (SELECT count(*) FROM cohort WHERE status='DELIVERED') AS delivered,
       count(accepted_at) AS assignments,
       count(accepted_at)-count(DISTINCT order_id) FILTER (WHERE accepted_at IS NOT NULL) AS duplicates,
       count(*) FILTER (WHERE accepted_at>=expires_at) AS late_accepts,
       (SELECT max(slots) FROM occupancy) AS peak_slots,
       (SELECT count(*) FROM occupancy WHERE slots>capacity) AS over_capacity,
       count(*) FILTER (WHERE released_at IS NULL) AS unreleased
FROM history;
