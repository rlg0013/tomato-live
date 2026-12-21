package main

import (
	"context"
	"fmt"
	"github.com/google/uuid"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func ready(t *testing.T, a *app, h http.Handler, c, s actor) order {
	t.Helper()
	var o order
	expect(t, call(h, "POST", "/api/orders", c.Token, fmt.Sprintf(`{"restaurant_id":"%s","total":25000}`, s.ID), "Idempotency-Key", uuid.NewString()), 201, &o)
	body := event(o.ID)
	expect(t, call(h, "POST", "/api/payments/webhook", "", body, "X-Signature", sign(a.secret, body, time.Now().Unix())), 200, nil)
	for _, status := range []string{"ACCEPTED", "READY"} {
		expect(t, call(h, "POST", "/api/orders/"+o.ID+"/status", s.Token, `{"status":"`+status+`"}`), 200, nil)
	}
	return o
}
func riderPath(v actor) string { return "/api/riders/" + v.ID }
func pending(t *testing.T, h http.Handler, v actor) []offer {
	t.Helper()
	var list struct{ Offers []offer }
	expect(t, call(h, "GET", riderPath(v)+"/offers", v.Token, ""), 200, &list)
	return list.Offers
}
func take(h http.Handler, v actor, f offer) *httptest.ResponseRecorder {
	return call(h, "POST", riderPath(v)+"/offers/"+f.ID+"/accept", v.Token, "")
}

func TestDispatchContention(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 1)
	v := actors["riders"][0]
	expect(t, call(h, "POST", riderPath(v)+"/location", v.Token, `{"lat":28.61,"lng":77.21,"seq":2}`), 200, nil)
	expect(t, call(h, "POST", riderPath(v)+"/location", v.Token, `{"lat":0,"lng":0,"seq":1}`), 409, nil)
	for range 12 {
		ready(t, a, h, actors["customers"][0], actors["restaurants"][0])
	}
	ctx := context.Background()
	results := make(chan error, 12)
	for range 12 {
		go func() { results <- a.dispatch(ctx) }()
	}
	for range 12 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	list := pending(t, h, v)
	if len(list) != 2 {
		t.Fatalf("expected capacity 2, got %d", len(list))
	}
	responses := make(chan *httptest.ResponseRecorder, 20)
	for i := range 20 {
		go func() { responses <- take(h, v, list[i%2]) }()
	}
	for range 20 {
		expect(t, <-responses, 200, nil)
	}
	var n int
	if err := a.db.QueryRow(ctx, "SELECT count(*) FROM offers WHERE accepted_at IS NOT NULL").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	for _, next := range []string{"PICKED_UP", "DELIVERED"} {
		expect(t, call(h, "POST", "/api/orders/"+list[0].Order+"/status", v.Token, `{"status":"`+next+`"}`), 200, nil)
	}
	if _, err := a.db.Exec(ctx, "UPDATE dispatch_jobs SET due_at=now() WHERE order_id IN (SELECT id FROM orders WHERE rider_id IS NULL)"); err != nil {
		t.Fatal(err)
	}
	if err := a.dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pending(t, h, v)) != 1 {
		t.Fatal("delivery failed to free a slot")
	}
}

func TestLateAcceptAndReoffer(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 3)
	near, far, offline := actors["riders"][0], actors["riders"][1], actors["riders"][2]
	ctx := context.Background()
	for i, v := range []actor{near, far, offline} {
		expect(t, call(h, "POST", riderPath(v)+"/location", v.Token, fmt.Sprintf(`{"lat":%f,"lng":77.21}`, []float64{28.611, 28.62, 28.61}[i])), 200, nil)
	}
	if _, err := a.db.Exec(ctx, "UPDATE locations SET seen_at=now()-interval '60 seconds' WHERE rider_id=$1", offline.ID); err != nil {
		t.Fatal(err)
	}
	o := ready(t, a, h, actors["customers"][0], actors["restaurants"][0])
	if err := a.dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	list := pending(t, h, near)
	if len(list) != 1 {
		t.Fatal("wrong nearest rider", list)
	}
	f := list[0]
	expect(t, take(h, far, f), 404, nil)
	tx, err := a.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT id FROM orders WHERE id=$1 FOR UPDATE", o.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = a.db.Exec(ctx, "UPDATE offers SET expires_at=clock_timestamp()+interval '500 milliseconds'"); err != nil {
		t.Fatal(err)
	}
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- take(h, near, f) }()
	time.Sleep(600 * time.Millisecond)
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	expect(t, <-result, 409, nil)
	if _, err = a.db.Exec(ctx, "UPDATE dispatch_jobs SET due_at=now()"); err != nil {
		t.Fatal(err)
	}
	if err = a.dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	next := pending(t, h, far)
	if len(next) != 1 || next[0].Order != o.ID {
		t.Fatal(next)
	}
	expect(t, take(h, far, next[0]), 200, nil)
	expect(t, take(h, near, f), 409, nil)
}
