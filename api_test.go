package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func testApp(t *testing.T) *app {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set TEST_DATABASE_URL to run integration tests")
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := pgxpool.NewWithConfig(ctx, cfg.Copy())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	name := "test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = db.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS postgis; CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := db.Exec(ctx, "DROP SCHEMA "+name+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	cfg.ConnConfig.RuntimeParams["search_path"] = name + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err = migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return &app{db: pool, key: []byte(uuid.NewString()), secret: []byte(uuid.NewString()), eval: true, wake: make(chan struct{}, 1)}
}
func call(h http.Handler, method, path, token, body string, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func expect(t *testing.T, w *httptest.ResponseRecorder, code int, dst any) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("wanted %d got %d: %s", code, w.Code, w.Body)
	}
	if dst != nil {
		if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
			t.Fatal(err)
		}
	}
	if code >= 400 && !strings.Contains(w.Body.String(), "request_id") {
		t.Fatal("missing error envelope")
	}
}

func seed(t *testing.T, h http.Handler, n int) map[string][]actor {
	t.Helper()
	var out map[string][]actor
	body := fmt.Sprintf(`{"riders":%d,"restaurants":2,"customers":2,"near":{"lat":28.61,"lng":77.21},"rider_capacity":2}`, n)
	expect(t, call(h, "POST", "/api/eval/actors", "", body), 200, &out)
	return out
}
func TestActors(t *testing.T) {
	a := testApp(t)
	h := a.routes()
	expect(t, call(h, "GET", "/healthz", "", ""), 200, nil)
	actors := seed(t, h, 100)
	for role, list := range actors {
		for _, v := range list {
			r := httptest.NewRequest("GET", "/", nil)
			r.Header.Set("Authorization", "Bearer "+v.Token)
			c, err := a.user(r, strings.TrimSuffix(role, "s"))
			if err != nil || c.Subject != v.ID {
				t.Fatal("bad token", err)
			}
			if c.Role == "rider" && v.Capacity != 2 {
				t.Fatal("capacity")
			}
			if _, err := a.user(r, "admin"); err != denied {
				t.Fatal("admin access")
			}
		}
	}
	expect(t, call(h, "POST", "/api/eval/actors", "", `{"riders":1,"near":{"lat":100,"lng":0}}`), 400, nil)
	a.eval = false
	expect(t, call(a.routes(), "POST", "/api/eval/actors", "", "{}"), 404, nil)
}
