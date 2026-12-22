package main

import (
	"context"
	"fmt"
	"sort"
	"testing"
)

func TestSpatialEligibility(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	ctx := context.Background()
	actors := seed(t, h, 3)
	c, s, riders := actors["customers"][0], actors["restaurants"][0], actors["riders"]
	sort.Slice(riders, func(i, j int) bool { return riders[i].ID < riders[j].ID })
	first, second, far := riders[0], riders[1], riders[2]
	for _, bad := range []string{`{"lat":91,"lng":0}`, `{"lat":0,"lng":-181}`, `{"lng":0}`, `{"lat":0,"lng":0,"seq":-1}`} {
		expect(t, call(h, "POST", riderPath(first)+"/location", first.Token, bad), 400, nil)
	}
	expect(t, call(h, "POST", riderPath(second)+"/location", first.Token, `{"lat":0,"lng":0}`), 403, nil)
	ping := func(v actor, lat, lng float64) {
		expect(t, call(h, "POST", riderPath(v)+"/location", v.Token, fmt.Sprintf(`{"lat":%.10f,"lng":%.10f}`, lat, lng)), 200, nil)
	}
	ping(far, -33.9, -70.7)
	place := func() string {
		o := ready(t, a, h, c, s)
		if err := a.dispatch(ctx); err != nil {
			t.Fatal(err)
		}
		return o.ID
	}
	cancel := func(id string) {
		expect(t, call(h, "POST", "/api/orders/"+id+"/status", s.Token, `{"status":"CANCELLED"}`), 200, nil)
	}
	id := place()
	if len(pending(t, h, far)) != 0 {
		t.Fatal("offered across continents")
	}
	cancel(id)
	ping(first, 28.61, 77.21)
	ping(second, 28.61, 77.21)
	id = place()
	if len(pending(t, h, first)) != 1 {
		t.Fatal("tie did not prefer smaller UUID")
	}
	cancel(id)
	ping(first, 28.63, 77.21)
	id = place()
	if len(pending(t, h, second)) != 1 {
		t.Fatal("nearest did not change after movement")
	}
	cancel(id)
	// Project exact distances along the geodesic from the restaurant.
	setDistance := func(v actor, metres int) {
		if _, err := a.db.Exec(ctx, `UPDATE locations SET point=ST_Project((SELECT point FROM actors WHERE id=$1),$2::float8,0.0::float8),seen_at=now() WHERE rider_id=$3`, s.ID, metres, v.ID); err != nil {
			t.Fatal(err)
		}
	}
	setDistance(first, 5001)
	setDistance(second, 4999)
	id = place()
	if len(pending(t, h, second)) != 1 {
		t.Fatal("inside radius missed")
	}
	cancel(id)
	if _, err := a.db.Exec(ctx, "UPDATE locations SET seen_at=now()-interval '60 seconds' WHERE rider_id=$1", second.ID); err != nil {
		t.Fatal(err)
	}
	id = place()
	for _, r := range riders {
		if len(pending(t, h, r)) > 0 {
			t.Fatal("offline or out-of-radius offer")
		}
	}
	ping(second, 28.61, 77.21)
	if _, err := a.db.Exec(ctx, "UPDATE dispatch_jobs SET due_at=now() WHERE order_id=$1", id); err != nil {
		t.Fatal(err)
	}
	if err := a.dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pending(t, h, second)) != 1 {
		t.Fatal("no recovery on fresh ping")
	}
}
