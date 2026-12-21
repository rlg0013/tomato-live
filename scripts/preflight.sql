-- Run with psql -X -f scripts/preflight.sql on a direct PostgreSQL connection.
-- Exercise schema installation and spatial dispatch primitives without committing.
\set ON_ERROR_STOP on
BEGIN;
SET LOCAL statement_timeout = '30s';
CREATE EXTENSION IF NOT EXISTS postgis;
CREATE SCHEMA tomato_preflight;
SET LOCAL search_path = tomato_preflight, public;
\ir ../schema.sql
\ir ../schema.sql
DO $$
DECLARE
  rider uuid := gen_random_uuid();
  nearby uuid;
BEGIN
  INSERT INTO actors(id,role,point,capacity)
    VALUES (rider,'rider',ST_SetSRID(ST_MakePoint(77.21,28.61),4326),2);
  INSERT INTO locations(rider_id,point) SELECT id,point FROM actors WHERE id=rider;
  INSERT INTO slots VALUES (rider,1),(rider,2);
  SELECT s.rider_id INTO nearby
  FROM slots s JOIN locations l USING (rider_id)
  WHERE ST_DWithin(l.point,ST_SetSRID(ST_MakePoint(77.211,28.61),4326)::geography,5000)
  ORDER BY s.num LIMIT 1 FOR UPDATE OF s SKIP LOCKED;
  IF nearby IS DISTINCT FROM rider THEN
    RAISE EXCEPTION 'No matching nearby rider';
  END IF;
END $$;
SELECT current_setting('server_version') AS postgres, postgis_version() AS postgis;
ROLLBACK;
