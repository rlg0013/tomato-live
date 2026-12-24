package main

import (
	"context"
	"encoding/json"
	"math"
	"net/http"

	"github.com/jackc/pgx/v5"
)

type coord struct{ lat, lng float64 }

func (p coord) metres(q coord) float64 {
	const rad = math.Pi / 180
	x, y := math.Sin((p.lat-q.lat)*rad/2), math.Sin((p.lng-q.lng)*rad/2)
	return 12742000 * math.Asin(math.Sqrt(min(1, x*x+math.Cos(p.lat*rad)*math.Cos(q.lat*rad)*y*y)))
}

type trip struct {
	id                string
	picked            bool
	start, shop, drop coord
	speed             float64
}
type stop struct {
	Order    string `json:"order_id"`
	Kind     string `json:"kind"`
	distance float64
	extra    int
}

// At most six legal permutations. Reject a new pair if either customer
// would wait over three extra minutes relative to a solo trip from here.
func plan(trips []trip, admission bool) []stop {
	if len(trips) == 0 {
		return []stop{}
	}
	if len(trips) > 2 {
		return nil
	}
	speed := max(2, min(15, trips[0].speed))
	var best []stop
	cost := math.Inf(1)
	var walk func(coord, float64, int, int, int, []stop)
	walk = func(pos coord, d float64, dwell, picked, done int, path []stop) {
		if d >= cost {
			return
		}
		if done == (1<<len(trips))-1 {
			cost = d
			best = append([]stop{}, path...)
			return
		}
		for i, t := range trips {
			bit := 1 << i
			if done&bit != 0 {
				continue
			}
			if !t.picked && picked&bit == 0 {
				walk(t.shop, d+pos.metres(t.shop), dwell+90, picked|bit, done, append(path, stop{Order: t.id, Kind: "pickup"}))
				continue
			}
			solo, extra := t.start.metres(t.drop), dwell
			if !t.picked {
				solo = t.start.metres(t.shop) + t.shop.metres(t.drop)
				extra -= 90
			}
			dist := d + pos.metres(t.drop)
			if admission && (dist-solo)*1.25/speed+float64(extra) > 180 {
				continue
			}
			walk(t.drop, dist, dwell, picked, done|bit, append(path, stop{t.id, "dropoff", dist, extra}))
		}
	}
	walk(trips[0].start, 0, 0, 0, 0, nil)
	return best
}

// Order mutations take their own order lock first. The rider row serializes
// cross-order route updates. No sibling order lock is requested here.
func lockRider(ctx context.Context, tx pgx.Tx, rider string) error {
	_, err := tx.Exec(ctx, "SELECT id FROM actors WHERE id=$1 FOR NO KEY UPDATE", rider)
	return err
}

func itinerary(ctx context.Context, tx pgx.Tx, rider, candidate string, admission bool) ([]stop, error) {
	rows, err := tx.Query(ctx, `WITH ids AS (
 SELECT order_id FROM offers WHERE rider_id=$1 AND (state='assigned' OR ($2::text<>'' AND state='pending'))
 UNION SELECT nullif($2,'')::uuid)
 SELECT o.id,o.status='PICKED_UP',ST_Y(origin.p::geometry),ST_X(origin.p::geometry),
 ST_Y(s.point::geometry),ST_X(s.point::geometry),ST_Y(o.destination::geometry),ST_X(o.destination::geometry),coalesce(l.speed_mps,5)
 FROM ids JOIN orders o ON o.id=ids.order_id JOIN actors s ON s.id=o.restaurant_id
 JOIN locations l ON l.rider_id=$1
 CROSS JOIN LATERAL (SELECT coalesce((
 SELECT a.point FROM orders p JOIN actors a ON a.id=p.restaurant_id
 WHERE p.rider_id=l.rider_id AND p.status='PICKED_UP' AND p.updated_at>l.seen_at
 ORDER BY p.updated_at DESC LIMIT 1),l.point) p) origin
 ORDER BY o.id`, rider, candidate)
	if err != nil {
		return nil, err
	}
	trips, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (trip, error) {
		var t trip
		err := row.Scan(&t.id, &t.picked, &t.start.lat, &t.start.lng, &t.shop.lat, &t.shop.lng, &t.drop.lat, &t.drop.lng, &t.speed)
		return t, err
	})
	if err != nil {
		return nil, err
	}
	return plan(trips, admission), nil
}

func refreshRoute(ctx context.Context, tx pgx.Tx, rider string, movement, admission bool) ([]string, error) {
	stops, err := itinerary(ctx, tx, rider, "", admission)
	if err != nil {
		return nil, err
	}
	if stops == nil {
		return nil, conflict("route_incompatible")
	}
	if !movement || len(stops) > 0 {
		_, err = tx.Exec(ctx, `INSERT INTO rider_routes VALUES($1,1,$2)
 ON CONFLICT(rider_id) DO UPDATE SET version=rider_routes.version+1,stops=excluded.stops
 WHERE rider_routes.stops<>excluded.stops`, rider, stops)
		if err != nil {
			return nil, err
		}
	}
	var ids []string
	for _, s := range stops {
		if s.Kind == "dropoff" {
			ids = append(ids, s.Order)
			if err := recordLeg(ctx, tx, s.Order, movement, &s.distance, s.extra); err != nil {
				return nil, err
			}
		}
	}
	return ids, nil
}

func (a *app) route(w http.ResponseWriter, r *http.Request) error {
	if err := a.rider(r); err != nil {
		return err
	}
	var version int64
	var stops json.RawMessage
	err := a.db.QueryRow(r.Context(), `SELECT coalesce(version,0),coalesce(stops,'[]') FROM actors a LEFT JOIN rider_routes ON rider_id=a.id WHERE a.id=$1`, r.PathValue("id")).Scan(&version, &stops)
	if err != nil {
		return err
	}
	reply(w, 200, map[string]any{"version": version, "stops": stops})
	return nil
}
