package main

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"io"
	"log"
	"net/http"
	"time"
)

func (a *app) rider(r *http.Request) error {
	c, err := a.user(r, "rider")
	if err != nil {
		return err
	}
	if c.Subject != r.PathValue("id") {
		return denied
	}
	return nil
}
func (a *app) location(w http.ResponseWriter, r *http.Request) error {
	if err := a.rider(r); err != nil {
		return err
	}
	var in struct {
		point
		Seq *int64 `json:"seq"`
	}
	if decode(r.Body, &in) != nil || !in.valid() || in.Seq != nil && *in.Seq < 0 {
		return invalid
	}
	ctx := r.Context()
	var changed []string
	err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO locations(rider_id,point,seq)
 VALUES($1,ST_SetSRID(ST_MakePoint($2,$3),4326),$4)
 ON CONFLICT(rider_id) DO UPDATE SET point=excluded.point,seq=excluded.seq,seen_at=clock_timestamp(),
 speed_mps=CASE
 WHEN excluded.seen_at-locations.seen_at>=interval '60 seconds' THEN NULL
 WHEN excluded.seen_at-locations.seen_at<interval '2 seconds' THEN locations.speed_mps
 ELSE 0.75*coalesce(locations.speed_mps,5)+0.25*least(15,
 ST_Distance(locations.point,excluded.point)/extract(epoch FROM excluded.seen_at-locations.seen_at)) END
 WHERE locations.seq IS NULL OR excluded.seq>locations.seq`, r.PathValue("id"), *in.Lng, *in.Lat, in.Seq)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return conflict("stale_location")
		}
		if err := lockRider(ctx, tx, r.PathValue("id")); err != nil {
			return err
		}
		changed, err = refreshRoute(ctx, tx, r.PathValue("id"), true, false)
		if err != nil {
			return err
		}
		for _, id := range changed {
			if _, err := tx.Exec(ctx, `DELETE FROM order_events WHERE order_id=$1 AND movement
 AND id <= (SELECT id FROM order_events WHERE order_id=$1 AND movement ORDER BY id DESC OFFSET 128 LIMIT 1)`, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, id := range changed {
		a.streams.signal(id)
	}
	reply(w, 200, map[string]bool{"updated": true})
	return nil
}

type offer struct {
	Radius int    `json:"radius_m"`
	ID     string `json:"offer_id"`
	Order  string `json:"order_id"`
}

func (a *app) offers(w http.ResponseWriter, r *http.Request) error {
	if err := a.rider(r); err != nil {
		return err
	}
	rows, err := a.db.Query(r.Context(), "SELECT id,order_id,radius_m FROM offers WHERE rider_id=$1 AND state='pending' AND expires_at>clock_timestamp() ORDER BY expires_at", r.PathValue("id"))
	if err != nil {
		return err
	}
	defer rows.Close()
	list := []offer{}
	for rows.Next() {
		var v offer
		if err := rows.Scan(&v.ID, &v.Order, &v.Radius); err != nil {
			return err
		}
		list = append(list, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	reply(w, 200, map[string][]offer{"offers": list})
	return nil
}

func (a *app) accept(w http.ResponseWriter, r *http.Request) error {
	if err := a.rider(r); err != nil {
		return err
	}
	// Clients send either an empty body or {}. Consume the bounded body
	// before replying so close-after-response clients see the status on Windows.
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		return invalid
	}
	rider, id := r.PathValue("id"), r.PathValue("offerId")
	if uuid.Validate(id) != nil {
		return invalid
	}
	ctx := r.Context()
	var o order
	var withdrawn bool
	var changed []string
	err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		var oid string
		if err := tx.QueryRow(ctx, "SELECT order_id FROM offers WHERE id=$1 AND rider_id=$2", id, rider).Scan(&oid); err != nil {
			return err
		}
		// Match dispatch lock order so a changed route can be requeued atomically.
		if _, err := tx.Exec(ctx, "SELECT order_id FROM dispatch_jobs WHERE order_id=$1 FOR UPDATE", oid); err != nil {
			return err
		}
		if err := o.load(tx.QueryRow(ctx, selectOrder+" FOR NO KEY UPDATE", oid)); err != nil {
			return err
		}
		var state string
		if err := tx.QueryRow(ctx, "SELECT state FROM offers WHERE id=$1 FOR UPDATE", id).Scan(&state); err != nil {
			return err
		}
		if state == "assigned" && o.Rider == rider {
			return nil
		}
		if o.Status != "READY" || o.Rider != "" {
			return conflict("order_unavailable")
		}
		if err := lockRider(ctx, tx, rider); err != nil {
			return err
		}
		// A newer ping can make a previously compatible detour infeasible.
		attempt, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		tag, err := attempt.Exec(ctx, `UPDATE offers SET state='assigned',accepted_at=clock_timestamp()
 WHERE id=$1 AND state='pending' AND expires_at>clock_timestamp()
 AND EXISTS (SELECT 1 FROM locations WHERE rider_id=$2 AND seen_at>clock_timestamp()-interval '60 seconds')`, id, rider)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return conflict("offer_unavailable")
		}
		o.Rider = rider
		if _, err = attempt.Exec(ctx, "UPDATE orders SET rider_id=$2,updated_at=clock_timestamp() WHERE id=$1", oid, rider); err != nil {
			return err
		}
		changed, err = refreshRoute(ctx, attempt, rider, false, true)
		if err == nil {
			return attempt.Commit(ctx)
		}
		if !errors.Is(err, conflict("route_incompatible")) {
			return err
		}
		if err = attempt.Rollback(ctx); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, "UPDATE offers SET state='released',released_at=clock_timestamp() WHERE id=$1", id); err != nil {
			return err
		}
		withdrawn = true
		_, err = tx.Exec(ctx, "UPDATE dispatch_jobs SET due_at=clock_timestamp() WHERE order_id=$1", oid)
		return err
	})
	if err != nil {
		return err
	}
	if withdrawn {
		select {
		case a.wake <- struct{}{}:
		default:
		}
		return conflict("route_incompatible")
	}
	for _, cid := range changed {
		a.streams.signal(cid)
	}
	reply(w, 200, o)
	return nil
}

func (a *app) worker(ctx context.Context) {
	for ctx.Err() == nil {
		job, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := a.dispatch(job)
		if err == nil {
			cancel()
			continue
		}
		var timer <-chan time.Time
		if errors.Is(err, pgx.ErrNoRows) {
			// Use the database clock for deadlines. An empty queue sleeps
			// until this process commits READY or restarts and scans again.
			var delay *float64
			err = a.db.QueryRow(job, "SELECT extract(epoch FROM min(due_at)-clock_timestamp())::float8 FROM dispatch_jobs").Scan(&delay)
			if err == nil && delay != nil {
				timer = time.After(max(10*time.Millisecond, time.Duration(*delay*float64(time.Second))))
			}
		}
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Printf("dispatch: %v", err)
			timer = time.After(time.Second)
		}
		select {
		case <-ctx.Done():
			return
		case <-a.wake:
		case <-timer:
		}
	}
}

// One durable job per READY order. Its next wake-up is either a retry
// or the deadline of the current reservation. HTTP never needs a job lock.
func (a *app) dispatch(ctx context.Context) error {
	return pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		var id string
		if err := tx.QueryRow(ctx, `SELECT order_id FROM dispatch_jobs WHERE due_at<=statement_timestamp()
 ORDER BY due_at,queued_at LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id); err != nil {
			return err
		}
		var o order
		if err := o.load(tx.QueryRow(ctx, selectOrder+" FOR NO KEY UPDATE", id)); err != nil {
			return err
		}
		if o.Status != "READY" || o.Rider != "" {
			_, err := tx.Exec(ctx, "DELETE FROM dispatch_jobs WHERE order_id=$1", id)
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE offers SET state='expired',released_at=clock_timestamp()
 WHERE order_id=$1 AND state='pending' AND expires_at<=clock_timestamp()`, id); err != nil {
			return err
		}

		if err := reserve(ctx, tx, o); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `WITH current_offer AS (
 SELECT max(expires_at) AS deadline FROM offers WHERE order_id=$1 AND state='pending')
 UPDATE dispatch_jobs SET due_at=coalesce(deadline,clock_timestamp()+interval '500 milliseconds'),
 last_empty_at=CASE WHEN deadline IS NULL THEN clock_timestamp() END
 FROM current_offer WHERE order_id=$1`, id)
		return err
	})
}

// A zone is the 5 km disk around this restaurant. Count waiting orders
// without offers and fresh physical slots, not just rider headcount.
func searchRadius(ctx context.Context, tx pgx.Tx, o order) (int, error) {
	var radius int
	err := tx.QueryRow(ctx, `WITH zone AS (SELECT point FROM actors WHERE id=$1),
 pressure AS (
 SELECT (SELECT count(*) FROM dispatch_jobs j JOIN orders x ON x.id=j.order_id
 JOIN actors shop ON shop.id=x.restaurant_id,zone
 WHERE x.status='READY' AND x.rider_id IS NULL AND ST_DWithin(shop.point,zone.point,5000)
 AND NOT EXISTS(SELECT FROM offers f WHERE f.order_id=x.id AND state='pending')) demand,
 (SELECT count(*) FROM slots s JOIN locations l ON l.rider_id=s.rider_id,zone
 WHERE l.seen_at>statement_timestamp()-interval '60 seconds' AND ST_DWithin(l.point,zone.point,5000)
 AND NOT EXISTS(SELECT FROM offers f WHERE f.rider_id=s.rider_id AND f.slot=s.num AND state IN ('assigned','pending'))) supply)
 UPDATE dispatch_jobs SET shortage_since=CASE WHEN demand>supply THEN coalesce(shortage_since,statement_timestamp())
 WHEN demand=supply THEN shortage_since END
 FROM pressure WHERE order_id=$2
 RETURNING CASE WHEN shortage_since<=statement_timestamp()-interval '5 seconds' THEN 10000
 WHEN shortage_since<=statement_timestamp()-interval '2 seconds' THEN 7500 ELSE 5000 END`, o.Restaurant, o.ID).Scan(&radius)
	return radius, err
}

func reserve(ctx context.Context, tx pgx.Tx, o order) error {
	radius, err := searchRadius(ctx, tx, o)
	if err != nil {
		return err
	}
	excluded := []string{}
	for {
		var rider string
		var slot int
		err = tx.QueryRow(ctx, `SELECT s.rider_id,s.num FROM actors shop
 JOIN locations l ON ST_DWithin(shop.point,l.point,$3)
 JOIN slots s ON s.rider_id=l.rider_id
 WHERE shop.id=$1 AND l.seen_at>clock_timestamp()-interval '60 seconds'
 AND NOT (s.rider_id=ANY($4::uuid[]))
 AND NOT EXISTS(SELECT 1 FROM offers f WHERE f.rider_id=s.rider_id AND f.slot=s.num AND f.state IN ('pending','assigned'))
 ORDER BY (SELECT max(expires_at) FROM offers WHERE order_id=$2 AND rider_id=s.rider_id) ASC NULLS FIRST,
 ST_Distance(shop.point,l.point),s.rider_id,s.num LIMIT 1 FOR UPDATE OF s SKIP LOCKED`, o.Restaurant, o.ID, radius, excluded).Scan(&rider, &slot)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// Release locks on rejected candidates before inspecting the next rider.
		sub, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		if err = lockRider(ctx, sub, rider); err != nil {
			return err
		}
		stops, err := itinerary(ctx, sub, rider, o.ID, true)
		if err != nil {
			return err
		}
		if stops == nil {
			if err = sub.Rollback(ctx); err != nil {
				return err
			}
			excluded = append(excluded, rider)
			continue
		}
		if _, err = sub.Exec(ctx, `INSERT INTO offers(id,order_id,rider_id,slot,radius_m)
 VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, uuid.NewString(), o.ID, rider, slot, radius); err != nil {
			return err
		}
		return sub.Commit(ctx)
	}
}
