package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestWorkerInterruptedBeforeAndAfterCommit(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 1)
	v := actors["riders"][0]
	expect(t, call(h, "POST", riderPath(v)+"/location", v.Token, `{"lat":28.61,"lng":77.21}`), 200, nil)
	o := ready(t, a, h, actors["customers"][0], actors["restaurants"][0])
	ctx, stop := context.WithTimeout(context.Background(), 8*time.Second)
	defer stop()
	// Pause after the insert and before the due time update. Only the
	// disposable schema has this trigger. Abort the worker transaction there.
	tx, err := a.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	var key int
	if err = tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&key); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", key); err != nil {
		t.Fatal(err)
	}
	if _, err = a.db.Exec(ctx, fmt.Sprintf(`CREATE FUNCTION hold_offer() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_advisory_xact_lock(%d); RETURN NEW; END $$;
 CREATE TRIGGER hold AFTER INSERT ON offers FOR EACH ROW EXECUTE FUNCTION hold_offer()`, key)); err != nil {
		t.Fatal(err)
	}
	job, abort := context.WithCancel(ctx)
	defer abort()
	result := make(chan error, 1)
	go func() { result <- a.dispatch(job) }()
	for {
		var waiting bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND objid=$1 AND NOT granted)`, uint32(key)).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	abort()
	if err = <-result; err == nil {
		t.Fatal("expected interrupted transaction")
	}
	if err = tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = a.db.Exec(ctx, "DROP TRIGGER hold ON offers"); err != nil {
		t.Fatal(err)
	}
	if len(pending(t, h, v)) != 0 {
		t.Fatal("uncommitted claim visible")
	}
	if err = a.dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	list := pending(t, h, v)
	if len(list) != 1 || list[0].Order != o.ID {
		t.Fatal(list)
	}
	// Simulate redelivery after the offer committed but before acknowledgement.
	if _, err = a.db.Exec(ctx, "UPDATE dispatch_jobs SET due_at=now()"); err != nil {
		t.Fatal(err)
	}
	if err = a.dispatch(ctx); err != nil {
		t.Fatal(err)
	}
	replay := pending(t, h, v)
	if len(replay) != 1 || replay[0].ID != list[0].ID {
		t.Fatal(replay)
	}
}

func TestCancellationAgainstAccept(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 1)
	c, s, v := actors["customers"][0], actors["restaurants"][0], actors["riders"][0]
	expect(t, call(h, "POST", riderPath(v)+"/location", v.Token, `{"lat":28.61,"lng":77.21}`), 200, nil)
	for range 10 {
		o := ready(t, a, h, c, s)
		ctx := context.Background()
		if err := a.dispatch(ctx); err != nil {
			t.Fatal(err)
		}
		f := pending(t, h, v)[0]
		barrier := make(chan struct{})
		accepted, cancelled := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
		go func() { <-barrier; accepted <- take(h, v, f) }()
		go func() {
			<-barrier
			cancelled <- call(h, "POST", "/api/orders/"+o.ID+"/status", s.Token, `{"status":"CANCELLED"}`)
		}()
		close(barrier)
		expect(t, <-cancelled, 200, nil)
		res := <-accepted
		if res.Code != 200 {
			expect(t, res, 409, nil)
		}
		expect(t, take(h, v, f), 409, nil)
		var ok bool
		if err := a.db.QueryRow(ctx, `SELECT o.status='CANCELLED' AND f.state='released'
 AND (f.accepted_at IS NULL OR f.accepted_at<=f.released_at)
 AND (f.accepted_at IS NOT NULL)=$2 FROM offers f JOIN orders o ON f.order_id=o.id WHERE f.id=$1`, f.ID, res.Code == 200).Scan(&ok); err != nil || !ok {
			t.Fatal(err, ok)
		}
	}
}

func TestCapacityOneAndTwo(t *testing.T) {
	for _, capacity := range []int{1, 2} {
		t.Run(fmt.Sprint(capacity), func(t *testing.T) {
			a := testApp(t)
			h := a.routes()
			var actors map[string][]actor
			expect(t, call(h, "POST", "/api/eval/actors", "", fmt.Sprintf(`{"riders":1,"restaurants":1,"customers":1,"near":{"lat":28.61,"lng":77.21},"rider_capacity":%d}`, capacity)), 200, &actors)
			v := actors["riders"][0]
			expect(t, call(h, "POST", riderPath(v)+"/location", v.Token, `{"lat":28.61,"lng":77.21}`), 200, nil)
			for range 20 {
				ready(t, a, h, actors["customers"][0], actors["restaurants"][0])
			}
			ctx := context.Background()
			errors := make(chan error, 20)
			for range 20 {
				go func() { errors <- a.dispatch(ctx) }()
			}
			for range 20 {
				if err := <-errors; err != nil {
					t.Fatal(err)
				}
			}
			if got := len(pending(t, h, v)); got != capacity {
				t.Fatalf("%d pending, capacity %d", got, capacity)
			}
		})
	}
}

func TestAdminDelayEvidence(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 1)
	c, s := actors["customers"][0], actors["restaurants"][0]
	var o order
	expect(t, call(h, "POST", "/api/orders", c.Token, fmt.Sprintf(`{"restaurant_id":"%s","total":25000}`, s.ID), "Idempotency-Key", uuid.NewString()), 201, &o)
	raw := event(o.ID)
	expect(t, call(h, "POST", "/api/payments/webhook", "", raw, "X-Signature", sign(a.secret, raw, time.Now().Unix())), 200, nil)
	expect(t, call(h, "POST", "/api/orders/"+o.ID+"/status", s.Token, `{"status":"ACCEPTED"}`), 200, nil)
	admin, err := a.token(uuid.NewString(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	var out supportResult
	check := func(reason string) {
		expect(t, ask(a, actor{Token: admin}, o.ID, "track order"), 200, &out)
		if out.Reason != reason || len(out.Tools) != 2 {
			t.Fatal(out)
		}
	}
	check("UNKNOWN")
	if _, err := a.db.Exec(context.Background(), "UPDATE orders SET updated_at=now()-interval '21 minutes' WHERE id=$1", o.ID); err != nil {
		t.Fatal(err)
	}
	check("PREP_OVER_TARGET")
	expect(t, call(h, "POST", "/api/orders/"+o.ID+"/status", c.Token, `{"status":"CANCELLED"}`), 200, nil)
	check("CANCELLED")
}
