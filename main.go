package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schema string

type app struct {
	db          *pgxpool.Pool
	key, secret []byte
	eval        bool
	wake        chan struct{}
	streams     subscriptions
}

func migrate(ctx context.Context, db *pgxpool.Pool) error {
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(515192)"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, schema)
		return err
	})
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	key, secret := os.Getenv("JWT_SECRET"), os.Getenv("WEBHOOK_SECRET")
	if os.Getenv("DATABASE_URL") == "" || len(key) < 32 || secret == "" || key == secret {
		log.Fatal("Set DATABASE_URL, JWT_SECRET (32+ bytes) and a separate WEBHOOK_SECRET")
	}
	db, err := pgxpool.New(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		log.Fatal("invalid DATABASE_URL")
	}
	defer db.Close()
	if err = migrate(ctx, db); err != nil {
		log.Fatal(err)
	}
	a := app{db: db, key: []byte(key), secret: []byte(secret), eval: os.Getenv("ENABLE_EVAL") == "true", wake: make(chan struct{}, 1)}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	srv := &http.Server{Addr: os.Getenv("HOST") + ":" + port, Handler: a.routes(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		log.Printf("Listening on %s, evaluator=%t", srv.Addr, a.eval)
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	go a.worker(ctx)
	<-ctx.Done()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srv.Shutdown(shutdown)
}

type problem struct {
	status        int
	code, message string
}

func (p problem) Error() string { return p.code }

var invalid = problem{400, "invalid_request", "Check the request body, path and required headers"}
var denied = problem{403, "forbidden", "Access denied"}
var missing = problem{404, "not_found", "Resource not found"}

func conflict(code string) problem {
	return problem{409, code, "Request conflicts with the current state"}
}
func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

type endpoint func(http.ResponseWriter, *http.Request) error

func (h endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := uuid.NewString()
	w.Header().Set("X-Request-ID", id)
	w.Header().Set("Cache-Control", "no-store")
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	err := h(w, r.WithContext(ctx))
	if err == nil {
		return
	}
	var p problem
	if errors.Is(err, pgx.ErrNoRows) {
		p = missing
	} else if !errors.As(err, &p) {
		log.Printf("request %s %s: %v", id, r.Pattern, err)
		p = problem{500, "internal", "Internal error"}
	}
	reply(w, p.status, map[string]any{"error": map[string]string{"code": p.code, "message": p.message, "request_id": id}})
}
func decode(body io.Reader, dst any) error {
	d := json.NewDecoder(body)
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil || d.Decode(new(any)) != io.EOF {
		return invalid
	}
	return nil
}
func (a *app) routes() http.Handler {
	m := http.NewServeMux()
	handle := func(pattern string, h http.Handler) { m.Handle(pattern, a.limited(pattern, h)) }
	m.HandleFunc("GET /docs", docs)
	m.HandleFunc("GET /openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		w.Write(spec)
	})
	m.Handle("GET /{$}", http.RedirectHandler("/docs", 302))
	handle("POST /api/orders", endpoint(a.create))
	handle("GET /api/orders/{id}", endpoint(a.get))
	handle("GET /api/orders/{id}/track", http.HandlerFunc(a.track))
	handle("POST /api/orders/{id}/status", endpoint(a.status))
	handle("POST /api/payments/webhook", endpoint(a.pay))
	handle("POST /api/support/ask", endpoint(a.support))
	handle("POST /api/riders/{id}/location", endpoint(a.location))
	handle("GET /api/riders/{id}/route", endpoint(a.route))
	handle("GET /api/riders/{id}/offers", endpoint(a.offers))
	handle("POST /api/riders/{id}/offers/{offerId}/accept", endpoint(a.accept))
	// Periodic platform liveness probes must not keep a serverless database awake.
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]string{"status": "ok"})
	})
	m.Handle("GET /readyz", endpoint(func(w http.ResponseWriter, r *http.Request) error {
		if err := a.db.Ping(r.Context()); err != nil {
			return problem{503, "unavailable", "Database unavailable"}
		}
		reply(w, 200, map[string]string{"status": "ok"})
		return nil
	}))
	if a.eval {
		handle("POST /api/eval/actors", endpoint(a.actors))
	}
	m.Handle("/", endpoint(func(w http.ResponseWriter, r *http.Request) error { return missing }))
	return m
}
