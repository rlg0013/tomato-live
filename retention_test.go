package main

import (
	"context"
	"testing"
	"time"
)

func TestMotionAndHistory(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 1)
	v := actors["riders"][0]
	ctx := context.Background()
	ping := func(body string) { expect(t, call(h, "POST", riderPath(v)+"/location", v.Token, body), 200, nil) }
	ping(`{"lat":28.612,"lng":77.21}`)
	o := ready(t, a, h, actors["customers"][0], actors["restaurants"][0])
	if err := a.dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	expect(t, take(h, v, pending(t, h, v)[0]), 200, nil)
	latest := func() update {
		items, err := a.updates(ctx, o.ID, 0)
		if err != nil || len(items) != 1 {
			t.Fatal(err)
		}
		u := items[0]
		u.estimate(time.Now())
		return u
	}
	age := func() {
		if _, err := a.db.Exec(ctx, "UPDATE locations SET seen_at=clock_timestamp()-interval '5 seconds'"); err != nil {
			t.Fatal(err)
		}
	}
	initial := latest()
	age()
	ping(`{"lat":28.612,"lng":77.21}`)
	stopped := latest()
	if stopped.Speed == nil || *stopped.Speed != 3.75 || *stopped.ETA <= *initial.ETA {
		t.Fatal("stop should increase ETA", stopped)
	}
	age()
	ping(`{"lat":28.62,"lng":77.21}`)
	detour := latest()
	if *detour.ETA <= *stopped.ETA || *detour.Speed > 6.57 {
		t.Fatal("detour or outlier not handled", detour)
	}
	for range 128 {
		ping(`{"lat":28.62,"lng":77.21}`)
	}
	var movements, states int
	err := a.db.QueryRow(ctx, "SELECT count(*) FILTER (WHERE movement),count(*) FILTER (WHERE NOT movement) FROM order_events WHERE order_id=$1", o.ID).Scan(&movements, &states)
	if err != nil || movements != 128 || states != 4 {
		t.Fatal(movements, states, err)
	}
}

func TestSignalsCoalesceAndUnsubscribe(t *testing.T) {
	var s subscriptions
	a, offA := s.subscribe("a")
	b, offB := s.subscribe("b")
	other, offOther := s.subscribe("a")
	for range 1000 {
		s.signal("a")
	}
	if len(a) != 1 || len(other) != 1 || len(b) != 0 {
		t.Fatal("invalid fan-out")
	}
	offA()
	offB()
	offOther()
	if len(s.orders) != 0 {
		t.Fatal("leaked subscribers")
	}
}
