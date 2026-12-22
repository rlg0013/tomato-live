package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLiveStream(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 1)
	c, s, v := actors["customers"][0], actors["restaurants"][0], actors["riders"][0]
	o := ready(t, a, h, c, s)
	path := "/api/orders/" + o.ID + "/track"
	expect(t, call(h, "GET", path, actors["customers"][1].Token, ""), 403, nil)
	srv := httptest.NewServer(h)
	defer srv.Close()
	client := http.Client{Timeout: 10 * time.Second}
	connect := func(last string) (*bufio.Scanner, func()) {
		req, _ := http.NewRequest("GET", srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+c.Token)
		req.Header.Set("Last-Event-ID", last)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if res.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatal(res.Status)
		}
		return bufio.NewScanner(res.Body), func() { res.Body.Close() }
	}
	read := func(scanner *bufio.Scanner) (string, update) {
		t.Helper()
		var id string
		var u update
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "id: ") {
				id = line[4:]
			}
			if strings.HasPrefix(line, "data: ") {
				if err := json.Unmarshal([]byte(line[6:]), &u); err != nil {
					t.Fatal(err)
				}
				return id, u
			}
		}
		t.Fatal("missing event", scanner.Err())
		return "", u
	}
	stream, closeFirst := connect("")
	defer closeFirst()
	_, snap := read(stream)
	if snap.Status != "READY" || snap.ETA != nil {
		t.Fatal(snap)
	}
	ping := func(body string) { expect(t, call(h, "POST", riderPath(v)+"/location", v.Token, body), 200, nil) }
	ping(`{"lat":28.62,"lng":77.21}`)
	if err := a.dispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
	expect(t, take(h, v, pending(t, h, v)[0]), 200, nil)
	cursor, initial := read(stream)
	if cursor == "" || initial.ETA == nil || *initial.ETA <= 90 {
		t.Fatal(initial)
	}
	closeFirst()
	ping(`{"lat":28.611,"lng":77.21}`)
	status := func(next string) {
		expect(t, call(h, "POST", "/api/orders/"+o.ID+"/status", v.Token, `{"status":"`+next+`"}`), 200, nil)
	}
	status("PICKED_UP")
	resumed, closeSecond := connect(cursor)
	defer closeSecond()
	_, moved := read(resumed)
	pickedCursor, picked := read(resumed)
	if moved.Lat == nil || *moved.Lat != 28.611 || moved.ETA == nil || *moved.ETA >= *initial.ETA || picked.Status != "PICKED_UP" {
		t.Fatal(moved, picked)
	}
	closeSecond()
	if _, err := a.db.Exec(context.Background(), "UPDATE order_events SET observed_at=now()-interval '61 seconds' WHERE order_id=$1 AND position IS NOT NULL", o.ID); err != nil {
		t.Fatal(err)
	}
	stale, closeStale := connect(pickedCursor)
	defer closeStale()
	_, lost := read(stale)
	if !lost.Stale || lost.Lat != nil || lost.ETA != nil {
		t.Fatal("missing signal loss on resume", lost)
	}
	ping(`{"lat":28.612,"lng":77.21}`)
	_, restored := read(stale)
	if restored.Stale || restored.ETA == nil {
		t.Fatal("no recovery", restored)
	}
	status("DELIVERED")
	_, last := read(stale)
	if last.Status != "DELIVERED" || last.Lat != nil || last.ETA != nil {
		t.Fatal(last)
	}
	replay, closeReplay := connect(cursor)
	defer closeReplay()
	for {
		_, event := read(replay)
		if event.Lat != nil || event.Lng != nil || event.ETA != nil {
			t.Fatal("historical position exposed", event)
		}
		if event.Status == "DELIVERED" {
			break
		}
	}
}
