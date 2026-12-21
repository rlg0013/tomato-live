package main

import (
	"context"
	"testing"
	"time"
)

func TestWorkerIdleWakeAndRestart(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 1)
	rider := actors["riders"][0]
	expect(t, call(h, "POST", riderPath(rider)+"/location", rider.Token, `{"lat":28.61,"lng":77.21}`), 200, nil)
	start := func() func() {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); a.worker(ctx) }()
		return func() { cancel(); <-done }
	}
	waitOffer := func(id string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			for _, f := range pending(t, h, rider) {
				if f.Order == id {
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("missing offer", id)
	}
	before := a.db.Stat().AcquireCount()
	stop := start()
	defer stop()
	until := time.Now().Add(3 * time.Second)
	for a.db.Stat().AcquireCount() < before+2 && time.Now().Before(until) {
		time.Sleep(10 * time.Millisecond)
	}
	idle := a.db.Stat().AcquireCount()
	if idle < before+2 {
		t.Fatal("worker never scanned the queue")
	}
	for range 5 {
		expect(t, call(h, "GET", "/healthz", "", ""), 200, nil)
		time.Sleep(100 * time.Millisecond)
	}
	if got := a.db.Stat().AcquireCount() - idle; got != 0 {
		t.Fatalf("%d idle database acquisitions", got)
	}
	expect(t, call(h, "GET", "/readyz", "", ""), 200, nil)
	place := func() order { return ready(t, a, h, actors["customers"][0], actors["restaurants"][0]) }
	waitOffer(place().ID)
	stop()
	o := place()
	// A process crash discards any in-memory wake, but the job survives.
	a.wake = make(chan struct{}, 1)
	stopAgain := start()
	defer stopAgain()
	waitOffer(o.ID)
}
