package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func verified(header string, body, secret []byte, now int64) bool {
	stamp, sig, ok := strings.Cut(header, ",v1=")
	if !ok || !strings.HasPrefix(stamp, "t=") {
		return false
	}
	stamp = stamp[2:]
	t, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || t < now-300 || t > now+300 {
		return false
	}
	given, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(stamp + "."))
	mac.Write(body)
	return hmac.Equal(given, mac.Sum(nil))
}

func (a *app) pay(w http.ResponseWriter, r *http.Request) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return invalid
	}
	if !verified(r.Header.Get("X-Signature"), body, a.secret, time.Now().Unix()) {
		return problem{401, "bad_signature", "Invalid or expired signature"}
	}
	var in struct {
		ID   string `json:"id"`
		Type string `json:"type"`
		Data struct {
			Order  string `json:"order_id"`
			Amount int64  `json:"amount"`
		} `json:"data"`
	}
	if decode(bytes.NewReader(body), &in) != nil || strings.TrimSpace(in.ID) == "" || len(in.ID) > 200 || in.Type != "payment.succeeded" || uuid.Validate(in.Data.Order) != nil || in.Data.Amount < 1 {
		return invalid
	}
	ctx := r.Context()
	err = pgx.BeginFunc(ctx, a.db, func(tx pgx.Tx) error {
		var o order
		if err := o.load(tx.QueryRow(ctx, selectOrder+" FOR UPDATE", in.Data.Order)); err != nil {
			return err
		}
		if o.Total != in.Data.Amount {
			return conflict("amount_mismatch")
		}
		tag, err := tx.Exec(ctx, "INSERT INTO payments(event_id,order_id,amount) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING", in.ID, o.ID, o.Total)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return conflict("duplicate_payment")
		}
		// A late payment on a cancelled order never changes its lifecycle.
		_, err = tx.Exec(ctx, "UPDATE orders SET paid=true WHERE id=$1", o.ID)
		return err
	})
	if err != nil {
		return err
	}
	reply(w, 200, map[string]bool{"received": true})
	return nil
}
