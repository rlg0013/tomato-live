package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func sign(secret []byte, body string, stamp int64) string {
	mac := hmac.New(sha256.New, secret)
	fmt.Fprintf(mac, "%d.%s", stamp, body)
	return fmt.Sprintf("t=%d,v1=%x", stamp, mac.Sum(nil))
}
func event(id string) string {
	return fmt.Sprintf(`{ "id":"evt_%s", "type":"payment.succeeded","data":{"order_id":"%s","amount":25000}}`, id, id)
}
func TestOrderRaceAndPayment(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	actors := seed(t, h, 1)
	c, s := actors["customers"][0], actors["restaurants"][0]
	body := fmt.Sprintf(`{"restaurant_id":"%s","total":25000,"dropoff":{"lat":28.62,"lng":77.2}}`, s.ID)
	create := func(tok, b string) *httptest.ResponseRecorder {
		return call(h, "POST", "/api/orders", tok, b, "Idempotency-Key", "retry")
	}
	expect(t, create("", body), 401, nil)
	expect(t, create(s.Token, body), 403, nil)
	expect(t, call(h, "POST", "/api/orders", c.Token, body), 400, nil)
	results := make(chan *httptest.ResponseRecorder, 50)
	barrier := make(chan struct{})
	for range 50 {
		go func() { <-barrier; results <- create(c.Token, body) }()
	}
	close(barrier)
	var id string
	for range 50 {
		var o order
		expect(t, <-results, 201, &o)
		if o.ID == "" || id != "" && id != o.ID || o.Status != "PLACED" || o.Total != 25000 {
			t.Fatal("inconsistent response", o)
		}
		id = o.ID
	}
	expect(t, create(c.Token, strings.Replace(body, "25000", "25100", 1)), 409, nil)
	expect(t, create(actors["customers"][1].Token, body), 201, nil)
	path := "/api/orders/" + id
	expect(t, call(h, "GET", path, actors["customers"][1].Token, ""), 403, nil)
	status := func(next string) *httptest.ResponseRecorder {
		return call(h, "POST", path+"/status", s.Token, `{"status":"`+next+`"}`)
	}
	expect(t, status("READY"), 409, nil)
	expect(t, status("ACCEPTED"), 409, nil)
	raw := event(id)
	webhook := func(b, sig string) *httptest.ResponseRecorder {
		return call(h, "POST", "/api/payments/webhook", "", b, "X-Signature", sig)
	}
	now := time.Now().Unix()
	sig := sign(a.secret, raw, now)
	expect(t, webhook(raw+" ", sig), 401, nil)
	expect(t, webhook(raw, sign(a.secret, raw, now-301)), 401, nil)
	wrong := strings.Replace(raw, "25000", "25001", 1)
	expect(t, webhook(wrong, sign(a.secret, wrong, now)), 409, nil)
	expect(t, status("ACCEPTED"), 409, nil)
	for range 10 {
		go func() { results <- webhook(raw, sig) }()
	}
	accepted := 0
	for range 10 {
		w := <-results
		if w.Code == 200 {
			accepted++
		} else {
			expect(t, w, 409, nil)
		}
	}
	if accepted != 1 {
		t.Fatalf("%d payments processed", accepted)
	}
	other := strings.Replace(raw, "evt_", "other_", 1)
	expect(t, webhook(other, sign(a.secret, other, now)), 409, nil)
	expect(t, status("ACCEPTED"), 200, nil)
	expect(t, status("READY"), 200, nil)
	expect(t, status("READY"), 409, nil)
	var o order
	expect(t, create(c.Token, body), 201, &o)
	if o.Status != "PLACED" || o.Paid || o.ID != id {
		t.Fatal("creation response changed")
	}
	expect(t, call(h, "GET", path, c.Token, ""), 200, &o)
	if o.Status != "READY" || !o.Paid || o.Rider != "" {
		t.Fatal(o)
	}
	var jobs, events int
	if err := a.db.QueryRow(context.Background(), "SELECT (SELECT count(*) FROM dispatch_jobs),count(*) FROM order_events WHERE order_id=$1", id).Scan(&jobs, &events); err != nil || jobs != 1 || events != 3 {
		t.Fatal(jobs, events, err)
	}
}

func TestTransitions(t *testing.T) {
	states := []string{"PLACED", "ACCEPTED", "READY", "PICKED_UP", "DELIVERED", "CANCELLED"}
	legal := map[string][]string{
		"restaurant": {"PLACED ACCEPTED", "ACCEPTED READY", "PLACED CANCELLED", "ACCEPTED CANCELLED", "READY CANCELLED"},
		"customer":   {"PLACED CANCELLED", "ACCEPTED CANCELLED"},
		"admin":      {"PLACED CANCELLED", "ACCEPTED CANCELLED", "READY CANCELLED"},
		"rider":      {"READY PICKED_UP", "PICKED_UP DELIVERED"},
	}
	for role, allowed := range legal {
		c := claims{Role: role}
		c.Subject = role
		for _, from := range states {
			o := order{Status: from, Paid: true, Customer: "customer", Restaurant: "restaurant", Rider: "rider"}
			for _, to := range states {
				ok := false
				for _, pair := range allowed {
					if pair == from+" "+to {
						ok = true
					}
				}
				if (o.transition(c, to) == nil) != ok {
					t.Error(role, from, to)
				}
			}
		}
	}
}
