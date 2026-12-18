// Package ingress authenticates provider deliveries and hands them off for
// durable receipt.
package ingress

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/uttam282005/aier/internal/integrations/linear"
)

// Linear serves POST /webhooks/linear. It answers 200 once receive has
// recorded the delivery, or when the delivery needs no work. Linear treats any
// other status as a failure and retries.
func Linear(
	secret []byte,
	resolve func(ctx context.Context, organizationID string) (connectionID string, ok bool, err error),
	receive func(ctx context.Context, connectionID, deliveryID string, s linear.SessionEvent) error,
	log *slog.Logger,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, ok := readBody(w, r, 1<<20)
		if !ok {
			return
		}
		if err := linear.Verify(secret, raw, r.Header.Get("Linear-Signature"), time.Now()); err != nil {
			log.Warn("rejected Linear delivery", "reason", err)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		deliveryID := r.Header.Get("Linear-Delivery")
		if deliveryID == "" || len(deliveryID) > 128 {
			http.Error(w, "invalid delivery ID", http.StatusBadRequest)
			return
		}
		log := log.With("delivery", deliveryID)
		session, ok, err := linear.ParseSessionEvent(raw)
		if err != nil {
			log.Error("unreadable Linear delivery", "error", err)
			http.Error(w, "invalid payload", http.StatusBadRequest)
			return
		}
		if !ok {
			log.Info("ignored Linear delivery: not an agent session event the service handles")
			return
		}
		connectionID, known, err := resolve(r.Context(), session.OrganizationID)
		if err != nil {
			log.Error("resolve Linear connection", "error", err)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if !known {
			log.Warn("ignored Linear delivery from unknown workspace", "organization", session.OrganizationID)
			return
		}
		if err := receive(r.Context(), connectionID, deliveryID, session); err != nil {
			log.Error("record Linear delivery", "error", err)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
	})
}

// readBody reads at most limit bytes, answering 413 or 400 itself when it cannot.
func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "invalid body", http.StatusBadRequest)
		}
		return nil, false
	}
	return raw, true
}
