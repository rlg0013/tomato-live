-- Use a disposable local PostGIS DB. No permanent rows or schema changes.
\set ON_ERROR_STOP on
BEGIN;
CREATE TEMP TABLE geo_sample (
 rider_id integer PRIMARY KEY, point geography(Point,4326), seen_at timestamptz
);
CREATE INDEX sample_points ON geo_sample USING gist(point);
INSERT INTO geo_sample
SELECT i,ST_SetSRID(ST_MakePoint(76.71+(i%100)*0.01,28.11+(i/100)*0.01),4326),
 now()-make_interval(secs=>i%90) FROM generate_series(0,9999) i;
ANALYZE geo_sample;
EXPLAIN (ANALYZE,BUFFERS)
SELECT rider_id FROM geo_sample
WHERE ST_DWithin(point,'SRID=4326;POINT(77.21 28.61)'::geography,5000)
 AND seen_at>clock_timestamp()-interval '60 seconds'
ORDER BY ST_Distance(point,'SRID=4326;POINT(77.21 28.61)'::geography),rider_id LIMIT 1;
ROLLBACK;
