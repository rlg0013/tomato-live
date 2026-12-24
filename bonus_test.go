package main

import (
	"context"
	"github.com/google/uuid"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestBatchDetour(t *testing.T) {
	a := trip{id: "a", drop: coord{0, .03}, speed: 5}
	b := trip{id: "b", drop: coord{0, -.03}, speed: 5}
	if plan([]trip{a, b}, true) != nil {
		t.Fatal("opposite destinations must not be paired")
	}
	b.drop = coord{0, .031}
	stops := plan([]trip{a, b}, true)
	if len(stops) != 4 || stops[2].Order != "a" || stops[2].extra != 90 || stops[3].Order != "b" {
		t.Fatal(stops)
	}
	a.picked = true
	if len(plan([]trip{a, b}, true)) != 3 {
		t.Fatal("repeat pickup")
	}
}

func TestPickupNewerThanGPS(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 1)
	v := actors["riders"][0]
	ctx := context.Background()
	expect(t, call(h, "POST", riderPath(v)+"/location", v.Token, `{"lat":28.616,"lng":77.21}`), 200, nil)
	for i := 0; i < 2; i++ {
		o := ready(t, a, h, actors["customers"][i], actors["restaurants"][0])
		if _, err := a.db.Exec(ctx, `UPDATE orders SET destination=ST_SetSRID(ST_MakePoint(77.21,28.617),4326) WHERE id=$1`, o.ID); err != nil {
			t.Fatal(err)
		}
		if err := a.dispatch(ctx); err != nil {
			t.Fatal(err)
		}
	}
	offers := pending(t, h, v)
	if len(offers) != 2 {
		t.Fatal(offers)
	}
	expect(t, take(h, v, offers[0]), 200, nil)
	expect(t, call(h, "POST", "/api/orders/"+offers[0].Order+"/status", v.Token, `{"status":"PICKED_UP"}`), 200, nil)
	expect(t, take(h, v, offers[1]), 200, nil)
	var route struct {
		Version int
		Stops   []stop
	}
	expect(t, call(h, "GET", riderPath(v)+"/route", v.Token, ""), 200, &route)
	if route.Version != 3 || len(route.Stops) != 3 {
		t.Fatal(route)
	}
	for _, f := range offers {
		items, err := a.updates(ctx, f.Order, 0)
		if err != nil || len(items) != 1 {
			t.Fatal(err)
		}
		items[0].estimate(time.Now())
		if items[0].ETA == nil || *items[0].ETA < 270 {
			t.Fatal(items)
		}
	}
}

func TestSurgeSteps(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 1)
	v := actors["riders"][0]
	ctx := context.Background()
	o := ready(t, a, h, actors["customers"][0], actors["restaurants"][0])
	check := func(age int, want int) {
		t.Helper()
		err := pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "UPDATE dispatch_jobs SET shortage_since=clock_timestamp()-make_interval(secs=>$1)", age); err != nil {
				return err
			}
			got, err := searchRadius(ctx, tx, o)
			if err == nil && got != want {
				t.Errorf("age %d got %d want %d", age, got, want)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	check(0, 5000)
	check(3, 7500)
	check(6, 10000)
	expect(t, call(h, "POST", riderPath(v)+"/location", v.Token, `{"lat":28.61,"lng":77.21}`), 200, nil)
	check(6, 5000)
}

func TestDistributedBudget(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 1)
	c := actors["customers"][0]
	second := (&app{db: a.db, key: a.key}).routes()
	const path = "/api/support/ask"
	// Invalid requests count too. Retry once if the race crossed a minute.
	for round := 0; round < 2; round++ {
		results := make(chan *httptest.ResponseRecorder, 40)
		for i := range 40 {
			handler := h
			if i%2 == 1 {
				handler = second
			}
			go func() { results <- call(handler, "POST", path, c.Token, "{}") }()
		}
		rejected := 0
		for range 40 {
			w := <-results
			if w.Code == 429 {
				rejected++
				if w.Header().Get("Retry-After") == "" {
					t.Fatal("missing retry time")
				}
				expect(t, w, 429, nil)
			} else {
				expect(t, w, 400, nil)
			}
		}
		if rejected == 10 {
			break
		}
		if round == 1 {
			t.Fatal(rejected)
		}
		if _, err := a.db.Exec(context.Background(), "DELETE FROM request_buckets WHERE principal=$1", c.ID); err != nil {
			t.Fatal(err)
		}
	}
	expect(t, call(h, "POST", path, actors["customers"][1].Token, "{}"), 400, nil)
	expect(t, call(h, "POST", "/api/orders", c.Token, "{}"), 400, nil)
}

func TestDetourWithdrawalRequeues(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 2)
	v, next := actors["riders"][0], actors["riders"][1]
	ctx := context.Background()
	ping := func(r actor, point string) {
		expect(t, call(h, "POST", riderPath(r)+"/location", r.Token, point), 200, nil)
	}
	ping(v, `{"lat":28.61,"lng":77.21}`)
	for i := 0; i < 2; i++ {
		o := ready(t, a, h, actors["customers"][i], actors["restaurants"][0])
		if _, err := a.db.Exec(ctx, `UPDATE orders SET destination=ST_SetSRID(ST_MakePoint(77.21,28.64),4326) WHERE id=$1`, o.ID); err != nil {
			t.Fatal(err)
		}
		if err := a.dispatch(ctx); err != nil {
			t.Fatal(err)
		}
	}
	list := pending(t, h, v)
	if len(list) != 2 {
		t.Fatal(list)
	}
	expect(t, take(h, v, list[0]), 200, nil)
	expect(t, call(h, "POST", "/api/orders/"+list[0].Order+"/status", v.Token, `{"status":"PICKED_UP"}`), 200, nil)
	ping(v, `{"lat":28.625,"lng":77.21}`)
	expect(t, take(h, v, list[1]), 409, nil)
	if len(pending(t, h, v)) != 0 {
		t.Fatal("reservation still active")
	}
	ping(next, `{"lat":28.611,"lng":77.21}`)
	if err := a.dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	retry := pending(t, h, next)
	if len(retry) != 1 || retry[0].Order != list[1].Order {
		t.Fatal(retry)
	}
	expect(t, take(h, next, retry[0]), 200, nil)
}

func TestAcceptConsumesClientBody(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	v := seed(t, h, 1)["riders"][0]
	body := strings.NewReader("{}")
	req := httptest.NewRequest("POST", riderPath(v)+"/offers/"+uuid.NewString()+"/accept", body)
	req.Header.Set("Authorization", "Bearer "+v.Token)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	expect(t, w, 404, nil)
	if body.Len() != 0 {
		t.Fatal("body left unread on close")
	}
}
