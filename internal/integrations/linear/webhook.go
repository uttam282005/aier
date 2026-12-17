package linear

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

// NewWebhookHandler authenticates deliveries before handing their original
// bytes to receive. A receiver must return nil only after durable receipt.
func NewWebhookHandler(secret []byte, receive func(context.Context, string, []byte) error) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhooks/linear", func(w http.ResponseWriter, r *http.Request) {
		if len(secret) == 0 || receive == nil {
			http.Error(w, "receiver unavailable", http.StatusServiceUnavailable)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
		if err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		signature, err := hex.DecodeString(r.Header.Get("Linear-Signature"))
		mac := hmac.New(sha256.New, secret)
		mac.Write(raw)
		if err != nil || !hmac.Equal(mac.Sum(nil), signature) {
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}
		var envelope struct {
			Timestamp int64 `json:"webhookTimestamp"`
		}
		deliveryID := r.Header.Get("Linear-Delivery")
		if err := json.Unmarshal(raw, &envelope); err != nil || deliveryID == "" || envelope.Timestamp == 0 {
			http.Error(w, "invalid delivery", http.StatusBadRequest)
			return
		}
		age := time.Since(time.UnixMilli(envelope.Timestamp))
		if age < -time.Minute || age > time.Minute {
			http.Error(w, "expired delivery", http.StatusUnauthorized)
			return
		}
		if err := receive(r.Context(), deliveryID, raw); err != nil {
			http.Error(w, "could not record delivery", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return mux
}
