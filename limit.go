package main

import (
	"net"
	"net/http"
	"strconv"
	"strings"
)

// Fixed windows use the database clock across replicas. Store one row per
// principal and route, even if a client keeps retrying over the limit.
func (a *app) limited(pattern string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var allowed bool
		endpoint(func(w http.ResponseWriter, r *http.Request) error {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				host = r.RemoteAddr
			}
			principal := "peer:" + host
			limit := 600
			switch pattern {
			case "POST /api/eval/actors":
				limit = 30
			case "POST /api/payments/webhook":
				limit = 3000
			default:
				if c, err := a.user(r, "rider", "admin", "customer", "restaurant"); err == nil {
					principal = c.Subject
					if strings.HasSuffix(pattern, "/support/ask") {
						limit = 30
					}
				}
			}
			var hits, wait int
			err = a.db.QueryRow(r.Context(), `WITH t AS (SELECT statement_timestamp() AS ts)
    INSERT INTO request_buckets(principal,route,window_start,hits)
    SELECT $1,$2,date_trunc('minute',ts),1 FROM t
    ON CONFLICT(principal,route) DO UPDATE SET
     hits=CASE WHEN request_buckets.window_start<excluded.window_start THEN 1 ELSE least(request_buckets.hits+1,$3::int+1) END,
     window_start=greatest(request_buckets.window_start,excluded.window_start)
    RETURNING hits,greatest(1,ceil(extract(epoch from window_start+interval '1 minute'-statement_timestamp())))::int`, principal, pattern, limit).Scan(&hits, &wait)
			if err != nil {
				return err
			}
			w.Header().Set("RateLimit-Limit", strconv.Itoa(limit))
			w.Header().Set("RateLimit-Remaining", strconv.Itoa(max(0, limit-hits)))
			if hits > limit {
				w.Header().Set("Retry-After", strconv.Itoa(wait))
				return problem{429, "rate_limited", "Wait until the next request window"}
			}
			allowed = true
			return nil
		}).ServeHTTP(w, r)
		if allowed {
			next.ServeHTTP(w, r)
		}
	})
}
