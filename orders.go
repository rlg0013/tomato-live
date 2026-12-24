package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"net/http"
	"strings"
)

type order struct {
	ID         string `json:"id"`
	Status     string `json:"status"`
	Total      int64  `json:"total"`
	Paid       bool   `json:"paid"`
	Customer   string `json:"customer_id"`
	Restaurant string `json:"restaurant_id"`
	Rider      string `json:"rider_id,omitempty"`
}

const selectOrder = "SELECT id,status,total,paid,customer_id,restaurant_id,coalesce(rider_id::text,'') FROM orders WHERE id=$1"

func (o *order) load(row pgx.Row) error {
	return row.Scan(&o.ID, &o.Status, &o.Total, &o.Paid, &o.Customer, &o.Restaurant, &o.Rider)
}

func record(ctx context.Context, tx pgx.Tx, id string, movement bool) error {
	return recordLeg(ctx, tx, id, movement, nil, 0)
}
func recordLeg(ctx context.Context, tx pgx.Tx, id string, movement bool, distance *float64, extra int) error {
	_, err := tx.Exec(ctx, `INSERT INTO order_events(order_id,status,position,observed_at,speed_mps,movement,extra_dwell,metres)
	SELECT o.id,o.status,l.point,l.seen_at,l.speed_mps,$2,$4,coalesce($3::float8,
	CASE WHEN o.status='READY' THEN ST_Distance(l.point,s.point)+ST_Distance(s.point,o.destination)
	ELSE ST_Distance(l.point,o.destination) END)
	FROM orders o JOIN actors s ON o.restaurant_id=s.id
	LEFT JOIN locations l ON l.rider_id=o.rider_id AND o.status IN ('READY','PICKED_UP')
	WHERE o.id=$1`, id, movement, distance, extra)
	return err
}

func (a *app) create(w http.ResponseWriter, r *http.Request) error {
	c, err := a.user(r, "customer")
	if err != nil {
		return err
	}
	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	var in struct {
		Restaurant string `json:"restaurant_id"`
		Total      int64  `json:"total"`
		Dropoff    *point `json:"dropoff"`
	}
	if len(key) == 0 || len(key) > 200 || decode(r.Body, &in) != nil || uuid.Validate(in.Restaurant) != nil || in.Total <= 0 || in.Total > 100000000 || in.Dropoff != nil && !in.Dropoff.valid() {
		return invalid
	}
	data, _ := json.Marshal(in)
	hash := sha256.Sum256(data)
	o := order{ID: uuid.NewString(), Status: "PLACED", Customer: c.Subject, Restaurant: in.Restaurant, Total: in.Total}
	var lng, lat *float64
	if in.Dropoff != nil {
		lng, lat = in.Dropoff.Lng, in.Dropoff.Lat
	}
	ctx := r.Context()

	err = pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO orders(id,customer_id,restaurant_id,idem_key,request_hash,total,destination)
 SELECT $1,c.id,s.id,$4,$5,$6,COALESCE(ST_SetSRID(ST_MakePoint($7::float8,$8::float8),4326)::geography,c.point)
 FROM actors c, actors s WHERE c.id=$2 AND c.role='customer' AND s.id=$3 AND s.role='restaurant'
 ON CONFLICT(customer_id,idem_key) DO NOTHING`, o.ID, c.Subject, in.Restaurant, key, hash[:], in.Total, lng, lat)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 1 {
			return record(ctx, tx, o.ID, false)
		}
		// A separate statement sees the row even if a concurrent insert just committed.
		var prev []byte
		err = tx.QueryRow(ctx, "SELECT id,request_hash FROM orders WHERE customer_id=$1 AND idem_key=$2", c.Subject, key).Scan(&o.ID, &prev)
		if err != nil {
			return err
		}
		if !bytes.Equal(hash[:], prev) {
			return conflict("key_reused")
		}
		return nil
	})
	if err != nil {
		return err
	}
	reply(w, 201, o)
	return nil
}

func (a *app) get(w http.ResponseWriter, r *http.Request) error {
	c, err := a.user(r, "customer", "restaurant", "rider", "admin")
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	if uuid.Validate(id) != nil {
		return invalid
	}
	var o order
	if err = o.load(a.db.QueryRow(r.Context(), selectOrder, id)); err != nil {
		return err
	}
	if c.Role != "admin" && c.Subject != o.Customer && c.Subject != o.Restaurant && c.Subject != o.Rider {
		return denied
	}
	reply(w, 200, o)
	return nil
}

func (o order) transition(c claims, next string) error {
	restaurant := c.Role == "restaurant" && c.Subject == o.Restaurant
	rider := c.Role == "rider" && c.Subject == o.Rider
	customer := c.Role == "customer" && c.Subject == o.Customer
	switch next {
	case "ACCEPTED", "READY":
		if !restaurant {
			return denied
		}
		if next == "ACCEPTED" && o.Status == "PLACED" {
			if !o.Paid {
				return conflict("payment_required")
			}
			return nil
		}
		if next == "READY" && o.Status == "ACCEPTED" {
			return nil
		}
	case "PICKED_UP", "DELIVERED":
		if !rider {
			return denied
		}
		if (o.Status == "READY" && next == "PICKED_UP") || (o.Status == "PICKED_UP" && next == "DELIVERED") {
			return nil
		}
	case "CANCELLED":
		if !restaurant && !customer && c.Role != "admin" {
			return denied
		}
		if o.Status == "PLACED" || o.Status == "ACCEPTED" || o.Status == "READY" && !customer {
			return nil
		}
	default:
		return invalid
	}
	return conflict("invalid_transition")
}

func (a *app) status(w http.ResponseWriter, r *http.Request) error {
	c, err := a.user(r, "restaurant", "customer", "rider", "admin")
	if err != nil {
		return err
	}
	var in struct {
		Status string `json:"status"`
	}
	id := r.PathValue("id")
	if uuid.Validate(id) != nil || decode(r.Body, &in) != nil {
		return invalid
	}
	var o order
	ctx := r.Context()
	var changed []string
	err = pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		if err := o.load(tx.QueryRow(ctx, selectOrder+" FOR NO KEY UPDATE", id)); err != nil {
			return err
		}
		if err := o.transition(c, in.Status); err != nil {
			return err
		}
		if o.Rider != "" {
			if err := lockRider(ctx, tx, o.Rider); err != nil {
				return err
			}
		}
		o.Status = in.Status
		if o.Status == "DELIVERED" || o.Status == "CANCELLED" {
			if _, err := tx.Exec(ctx, `UPDATE order_events SET position=NULL,observed_at=NULL,metres=NULL,speed_mps=NULL WHERE order_id=$1 AND position IS NOT NULL`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "UPDATE offers SET state='released',released_at=clock_timestamp() WHERE order_id=$1 AND state IN ('pending','assigned')", id); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, "UPDATE orders SET status=$2,updated_at=clock_timestamp() WHERE id=$1", id, o.Status); err != nil {
			return err
		}
		if o.Status == "READY" {
			if _, err := tx.Exec(ctx, "INSERT INTO dispatch_jobs(order_id) VALUES ($1)", id); err != nil {
				return err
			}
		}
		if o.Rider != "" {
			var e error
			changed, e = refreshRoute(ctx, tx, o.Rider, false, false)
			if e != nil || o.Status == "PICKED_UP" {
				return e
			}
		}
		return record(ctx, tx, o.ID, false)
	})
	if err != nil {
		return err
	}
	for _, cid := range changed {
		a.streams.signal(cid)
	}
	a.streams.signal(o.ID)
	if o.Status == "READY" {
		// The committed job is durable. A single wake drains all due jobs.
		select {
		case a.wake <- struct{}{}:
		default:
		}
	}
	reply(w, 200, o)
	return nil
}
