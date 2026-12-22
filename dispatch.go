package main

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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
		rows, err := tx.Query(ctx, "SELECT id FROM orders WHERE rider_id=$1 AND status IN ('READY','PICKED_UP') ORDER BY id FOR UPDATE", r.PathValue("id"))
		if err != nil {
			return err
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		changed = ids
		for _, id := range ids {
			if err := record(ctx, tx, id, true); err != nil {
				return err
			}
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
	ID    string `json:"offer_id"`
	Order string `json:"order_id"`
}

func (a *app) offers(w http.ResponseWriter, r *http.Request) error {
	if err := a.rider(r); err != nil {
		return err
	}
	rows, err := a.db.Query(r.Context(), "SELECT id,order_id FROM offers WHERE rider_id=$1 AND state='pending' AND expires_at>clock_timestamp() ORDER BY expires_at", r.PathValue("id"))
	if err != nil {
		return err
	}
	defer rows.Close()
	list := []offer{}
	for rows.Next() {
		var v offer
		if err := rows.Scan(&v.ID, &v.Order); err != nil {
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
	rider, id := r.PathValue("id"), r.PathValue("offerId")
	if uuid.Validate(id) != nil {
		return invalid
	}
	ctx := r.Context()
	var o order
	err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		var oid string
		if err := tx.QueryRow(ctx, "SELECT order_id FROM offers WHERE id=$1 AND rider_id=$2", id, rider).Scan(&oid); err != nil {
			return err
		}
		// All changes to a claim take its order lock first. The slot is already reserved.
		if err := o.load(tx.QueryRow(ctx, selectOrder+" FOR UPDATE", oid)); err != nil {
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
		tag, err := tx.Exec(ctx, `UPDATE offers SET state='assigned',accepted_at=clock_timestamp()
 WHERE id=$1 AND state='pending' AND expires_at>clock_timestamp()
 AND EXISTS (SELECT 1 FROM locations WHERE rider_id=$2 AND seen_at>clock_timestamp()-interval '60 seconds')`, id, rider)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return conflict("offer_unavailable")
		}
		o.Rider = rider
		if _, err = tx.Exec(ctx, "UPDATE orders SET rider_id=$2,updated_at=clock_timestamp() WHERE id=$1", oid, rider); err != nil {
			return err
		}
		return record(ctx, tx, o.ID, false)
	})
	if err != nil {
		return err
	}
	a.streams.signal(o.ID)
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
 ORDER BY due_at LIMIT 1 FOR UPDATE SKIP LOCKED`).Scan(&id); err != nil {
			return err
		}
		var o order
		if err := o.load(tx.QueryRow(ctx, selectOrder+" FOR UPDATE", id)); err != nil {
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

		// Prefer an untried rider, then the least recently tried one if all timed out.
		// Lock a physical slot. The unique index also guards a stale statement snapshot.
		_, err := tx.Exec(ctx, `WITH candidate AS (
 SELECT s.rider_id,s.num FROM actors shop
 JOIN locations l ON ST_DWithin(shop.point,l.point,5000)
 JOIN slots s ON s.rider_id=l.rider_id
 WHERE shop.id=$1 AND l.seen_at>clock_timestamp()-interval '60 seconds'
 AND NOT EXISTS(SELECT 1 FROM offers f WHERE f.rider_id=s.rider_id AND f.slot=s.num AND f.state IN ('pending','assigned'))
 ORDER BY (SELECT max(expires_at) FROM offers WHERE order_id=$2 AND rider_id=s.rider_id) ASC NULLS FIRST,
 ST_Distance(shop.point,l.point),s.rider_id,s.num LIMIT 1 FOR UPDATE OF s SKIP LOCKED
 )
 INSERT INTO offers(id,order_id,rider_id,slot)
 SELECT $3,$2,rider_id,num FROM candidate ON CONFLICT DO NOTHING`, o.Restaurant, id, uuid.NewString())
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `WITH current_offer AS (
 SELECT max(expires_at) AS deadline FROM offers WHERE order_id=$1 AND state='pending')
 UPDATE dispatch_jobs SET due_at=coalesce(deadline,clock_timestamp()+interval '500 milliseconds'),
 last_empty_at=CASE WHEN deadline IS NULL THEN clock_timestamp() END
 FROM current_offer WHERE order_id=$1`, id)
		return err
	})
}
