package main

import (
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"net/http"
	"strings"
	"time"
)

type claims struct {
	Role string `json:"role"`
	jwt.RegisteredClaims
}

func (a *app) token(id, role string) (string, error) {
	now := time.Now()
	c := claims{role, jwt.RegisteredClaims{Subject: id, Issuer: "tomato", Audience: jwt.ClaimStrings{"tomato-api"}, IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(24 * time.Hour))}}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString(a.key)
}

func (a *app) user(r *http.Request, roles ...string) (claims, error) {
	var c claims
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	unauthorized := problem{401, "unauthorized", "A valid bearer token is required"}
	if !ok {
		return c, unauthorized
	}
	_, err := jwt.ParseWithClaims(raw, &c, func(*jwt.Token) (any, error) { return a.key, nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithIssuer("tomato"), jwt.WithAudience("tomato-api"), jwt.WithExpirationRequired())
	if err != nil || uuid.Validate(c.Subject) != nil {
		return c, unauthorized
	}
	for _, role := range roles {
		if c.Role == role {
			return c, nil
		}
	}
	return c, denied
}

type point struct {
	Lat *float64 `json:"lat"`
	Lng *float64 `json:"lng"`
}

func (p point) valid() bool {
	return p.Lat != nil && p.Lng != nil && *p.Lat >= -90 && *p.Lat <= 90 && *p.Lng >= -180 && *p.Lng <= 180
}

type actor struct {
	ID       string `json:"id"`
	Token    string `json:"token"`
	Capacity int    `json:"capacity,omitempty"`
}

func (a *app) actors(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Riders      int   `json:"riders"`
		Customers   int   `json:"customers"`
		Restaurants int   `json:"restaurants"`
		Near        point `json:"near"`
		Capacity    int   `json:"rider_capacity"`
	}
	if decode(r.Body, &in) != nil || !in.Near.valid() || in.Capacity < 0 || in.Capacity > 20 {
		return invalid
	}
	if in.Capacity == 0 {
		in.Capacity = 2
	}
	out := map[string][]actor{}
	batch := &pgx.Batch{}
	for role, n := range map[string]int{"rider": in.Riders, "restaurant": in.Restaurants, "customer": in.Customers} {
		if n < 0 || n > 1000 {
			return invalid
		}
		list := make([]actor, n)
		for i := range list {
			id := uuid.NewString()
			tok, err := a.token(id, role)
			if err != nil {
				return err
			}
			capacity := 0
			if role == "rider" {
				capacity = in.Capacity
			}
			list[i] = actor{id, tok, capacity}
			batch.Queue("INSERT INTO actors VALUES ($1,$2,ST_SetSRID(ST_MakePoint($3,$4),4326),$5)", id, role, *in.Near.Lng, *in.Near.Lat, capacity)
			if capacity > 0 {
				batch.Queue("INSERT INTO slots SELECT $1,n FROM generate_series(1,$2::int) n", id, capacity)
			}
		}
		out[role+"s"] = list
	}
	if batch.Len() == 0 {
		return invalid
	}
	if err := a.db.SendBatch(r.Context(), batch).Close(); err != nil {
		return err
	}
	reply(w, 200, out)
	return nil
}
