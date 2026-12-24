package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type update struct {
	Extra  int        `json:"-"`
	ID     int64      `json:"-"`
	Status string     `json:"status"`
	Lat    *float64   `json:"lat,omitempty"`
	Lng    *float64   `json:"lng,omitempty"`
	Seen   *time.Time `json:"observed_at,omitempty"`
	Metres *float64   `json:"-"`
	Speed  *float64   `json:"-"`
	ETA    *int       `json:"eta_seconds"`
	Stale  bool       `json:"stale"`
}

func (u *update) estimate(now time.Time) {
	u.ETA = nil
	if u.Seen == nil || u.Metres == nil {
		return
	}
	u.Stale = now.Sub(*u.Seen) >= 60*time.Second
	if u.Stale {
		u.Lat = nil
		u.Lng = nil
		return
	}
	speed := 5.0
	if u.Speed != nil {
		speed = max(2, min(15, *u.Speed))
	}
	sec := int(math.Ceil(*u.Metres * 1.25 / speed))
	if u.Status == "READY" {
		sec += 90
	}
	sec += u.Extra
	u.ETA = &sec
}

func (a *app) updates(ctx context.Context, id string, after int64) ([]update, error) {
	query := `SELECT id,status,ST_Y(position::geometry),ST_X(position::geometry),observed_at,metres,speed_mps,extra_dwell
 FROM order_events WHERE order_id=$1 AND id>$2
 AND (position IS NULL OR EXISTS(SELECT FROM orders WHERE id=$1 AND status IN ('READY','PICKED_UP'))) `
	if after == 0 {
		query += " ORDER BY id DESC LIMIT 1"
	} else {
		query += " ORDER BY id LIMIT 64"
	}
	rows, err := a.db.Query(ctx, query, id, after)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (update, error) {
		var u update
		err := row.Scan(&u.ID, &u.Status, &u.Lat, &u.Lng, &u.Seen, &u.Metres, &u.Speed, &u.Extra)
		return u, err
	})
}

// Notifications carry no personal data. One pending wake is enough because
// the subscriber reads every committed event after its durable cursor.
type subscriptions struct {
	mu     sync.Mutex
	orders map[string]map[chan struct{}]bool
}

func (s *subscriptions) subscribe(id string) (<-chan struct{}, func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.orders == nil {
		s.orders = make(map[string]map[chan struct{}]bool)
	}
	if s.orders[id] == nil {
		s.orders[id] = make(map[chan struct{}]bool)
	}
	ch := make(chan struct{}, 1)
	s.orders[id][ch] = true
	return ch, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.orders[id], ch)
		if len(s.orders[id]) == 0 {
			delete(s.orders, id)
		}
	}
}

func (s *subscriptions) signal(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ch := range s.orders[id] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (a *app) track(w http.ResponseWriter, r *http.Request) {
	// Run finite validation through the shared error handler. The stream itself
	// uses the request lifetime and never holds a connection while writing.
	var cursor int64
	var c claims
	var authorized bool
	id := r.PathValue("id")
	endpoint(func(w http.ResponseWriter, r *http.Request) error {
		var err error
		c, err = a.user(r, "customer")
		if err != nil {
			return err
		}
		if uuid.Validate(id) != nil {
			return invalid
		}
		var owner string
		if err = a.db.QueryRow(r.Context(), "SELECT customer_id,id FROM orders WHERE id=$1", id).Scan(&owner, &id); err != nil {
			return err
		}
		if owner != c.Subject {
			return denied
		}
		if last := r.Header.Get("Last-Event-ID"); last != "" {
			cursor, err = strconv.ParseInt(last, 10, 64)
			if err != nil || cursor < 0 {
				return invalid
			}
			var known bool
			if err = a.db.QueryRow(r.Context(), "SELECT EXISTS(SELECT 1 FROM order_events WHERE order_id=$1 AND id=$2)", id, cursor).Scan(&known); err != nil {
				return err
			}
			if !known {
				cursor = 0
			}
		}
		authorized = true
		return nil
	}).ServeHTTP(w, r)
	if !authorized {
		return
	}

	ctx, cancel := context.WithDeadline(r.Context(), c.ExpiresAt.Time)
	defer cancel()
	wake, unsubscribe := a.streams.subscribe(id)
	defer unsubscribe()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	send := func(msg string) bool {
		rc.SetWriteDeadline(time.Now().Add(5 * time.Second))
		defer rc.SetWriteDeadline(time.Time{})
		_, err := fmt.Fprint(w, msg)
		return err == nil && rc.Flush() == nil
	}
	if !send("retry: 1500\n\n") {
		return
	}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	var prev update
	if cursor > 0 {
		latest, err := a.updates(ctx, id, 0)
		if err != nil || len(latest) == 0 {
			return
		}
		if latest[0].ID == cursor {
			prev = latest[0]
			if prev.Status == "DELIVERED" || prev.Status == "CANCELLED" {
				cursor = 0
			}
		}
	}
	for {
		items, err := a.updates(ctx, id, cursor)
		if err != nil {
			return
		}
		if len(items) == 0 && prev.Seen != nil && !prev.Stale && time.Since(*prev.Seen) >= time.Minute {
			items = []update{prev}
		}
		for _, u := range items {
			u.estimate(time.Now())
			data, _ := json.Marshal(u)
			if !send(fmt.Sprintf("id: %d\nevent: tracking\ndata: %s\n\n", u.ID, data)) {
				return
			}
			cursor, prev = u.ID, u
			if u.Status == "DELIVERED" || u.Status == "CANCELLED" {
				return
			}
		}
		if len(items) == 64 {
			continue
		}
		var staleAt <-chan time.Time
		if prev.Seen != nil && !prev.Stale {
			staleAt = time.After(time.Until(prev.Seen.Add(time.Minute)))
		}
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			if !send(": keepalive\n\n") {
				return
			}
		case <-tick.C:
		case <-wake:
		case <-staleAt:
		}
	}
}
