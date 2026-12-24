package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

type supportResult struct {
	OrderID  string     `json:"order_id"`
	Status   string     `json:"status"`
	Answer   string     `json:"answer"`
	Intent   string     `json:"intent"`
	Tools    []string   `json:"tool_calls"`
	Reason   string     `json:"delay_reason,omitempty"`
	ETA      *int       `json:"eta_seconds"`
	Event    int64      `json:"event_id"`
	AsOf     time.Time  `json:"as_of"`
	Observed *time.Time `json:"last_ping_at,omitempty"`
}

// Bind the authorized order once. Neither tool accepts user-supplied arguments.
type orderTools struct {
	tx pgx.Tx
	id string
}

func (t orderTools) snapshot(ctx context.Context, out *supportResult) error {
	var paid, assigned bool
	var u update
	err := t.tx.QueryRow(ctx, `SELECT o.status,o.paid,o.rider_id IS NOT NULL,e.id,e.observed_at,e.metres,e.speed_mps,e.extra_dwell,transaction_timestamp()
 FROM orders o JOIN LATERAL (SELECT * FROM order_events WHERE order_id=o.id ORDER BY id DESC LIMIT 1) e ON true
 WHERE o.id=$1`, t.id).Scan(&u.Status, &paid, &assigned, &out.Event, &u.Seen, &u.Metres, &u.Speed, &u.Extra, &out.AsOf)
	if err != nil {
		return err
	}
	out.Tools = append(out.Tools, "get_order_snapshot")
	u.estimate(out.AsOf)
	out.Status, out.ETA, out.Observed = u.Status, u.ETA, u.Seen
	switch u.Status {
	case "PLACED":
		out.Answer = "Your order is placed. Payment confirmation is pending."
		if paid {
			out.Answer = "Payment is confirmed. The restaurant has not accepted your order yet."
		}
	case "ACCEPTED":
		out.Answer = "The restaurant accepted your order. It has not marked the food ready yet."
	case "READY":
		out.Answer = "Your food is ready and waiting for a rider."
		if assigned {
			out.Answer = "Your food is ready. A rider is assigned and pickup is pending."
		}
	case "PICKED_UP":
		out.Answer = "Your rider has picked up the food and is on the way."
	case "DELIVERED":
		out.Answer = "Your order was delivered."
	case "CANCELLED":
		out.Answer = "Your order was cancelled."
	default:
		return fmt.Errorf("unrecognized order state")
	}
	if u.Stale {
		out.Answer += " The rider's last signal is stale, so there is no reliable ETA."
	}
	if u.ETA != nil {
		out.Answer += fmt.Sprintf(" Estimated arrival in about %d minutes.", max(1, (*u.ETA+59)/60))
	}
	return nil
}

func (t orderTools) delay(ctx context.Context, out *supportResult) error {
	var paid, overdue, empty, pending, expired bool
	err := t.tx.QueryRow(ctx, `SELECT paid, updated_at<=now()-interval '20 minutes',
 EXISTS(SELECT FROM dispatch_jobs WHERE order_id=o.id AND last_empty_at IS NOT NULL),
 EXISTS(SELECT FROM offers WHERE order_id=o.id AND state='pending' AND expires_at>now()),
 EXISTS(SELECT FROM offers WHERE order_id=o.id AND (state='expired' OR (state='pending' AND expires_at<=now())))
 FROM orders o WHERE id=$1`, t.id).Scan(&paid, &overdue, &empty, &pending, &expired)
	if err != nil {
		return err
	}
	out.Tools = append(out.Tools, "get_delay_evidence")
	switch {
	case out.Status == "DELIVERED" || out.Status == "CANCELLED":
		out.Reason = out.Status
	case !paid:
		out.Reason = "PAYMENT_PENDING"
	case out.Status == "PLACED":
		out.Reason = "AWAITING_RESTAURANT"
	case out.Status == "ACCEPTED" && overdue:
		out.Reason = "PREP_OVER_TARGET"
		out.Answer += " Preparation has reached the 20-minute target."
	case out.Observed != nil && out.AsOf.Sub(*out.Observed) >= time.Minute:
		out.Reason = "STALE_SIGNAL"
	case out.Status == "READY" && out.Observed == nil && pending:
		out.Reason = "OFFER_PENDING"
		out.Answer += " A rider has an offer but has not accepted yet."
	case out.Status == "READY" && out.Observed == nil && expired:
		out.Reason = "OFFER_EXPIRED"
		out.Answer += " A pickup offer timed out."
	case out.Status == "READY" && out.Observed == nil && empty:
		out.Reason = "WAITING_FOR_RIDER"
		out.Answer += " Dispatch could not reserve an eligible rider on its last search."
	default:
		out.Reason = "UNKNOWN"
		out.Answer += " The available records do not confirm a cause for a delay."
	}
	return nil
}

func (a *app) support(w http.ResponseWriter, r *http.Request) error {
	c, err := a.user(r, "customer", "admin")
	if err != nil {
		return err
	}
	var in struct {
		Order    string `json:"order_id"`
		Question string `json:"question"`
	}
	if decode(r.Body, &in) != nil || uuid.Validate(in.Order) != nil || strings.TrimSpace(in.Question) == "" || len(in.Question) > 1024 {
		return invalid
	}
	ctx := r.Context()
	out := supportResult{OrderID: in.Order}
	// Both tools observe one committed order version, even during pickup.
	err = pgx.BeginTxFunc(ctx, a.db, pgx.TxOptions{AccessMode: pgx.ReadOnly, IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		var owner string
		if err := tx.QueryRow(ctx, "SELECT customer_id FROM orders WHERE id=$1", in.Order).Scan(&owner); err != nil {
			return err
		}
		if c.Role != "admin" && owner != c.Subject {
			return denied
		}
		out.Intent = router.classify(in.Question)
		tools := orderTools{tx, in.Order}
		if err := tools.snapshot(ctx, &out); err != nil {
			return err
		}
		if out.Intent != "status" || c.Role == "admin" {
			return tools.delay(ctx, &out)
		}
		return nil
	})
	if err != nil {
		return err
	}
	reply(w, 200, out)
	return nil
}
