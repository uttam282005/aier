package ingress

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/uttam282005/aier/internal/integrations/github"
)

// GitHub serves POST /webhooks/github. It acts on merged pull requests and
// answers 200 to every other verified event. GitHub sends no timestamp, so
// replays are caught by the delivery ID instead.
func GitHub(
	secret []byte,
	resolve func(ctx context.Context, installationID string) (connectionID string, ok bool, err error),
	receive func(ctx context.Context, connectionID, deliveryID string, m github.MergedPullRequest) error,
	log *slog.Logger,
	onFollowUp ...func(ctx context.Context, connectionID, deliveryID string, f github.FollowUpEvent) error,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, ok := readBody(w, r, 5<<20)
		if !ok {
			return
		}
		if err := github.Verify(secret, raw, r.Header.Get("X-Hub-Signature-256")); err != nil {
			log.Warn("rejected GitHub delivery", "reason", err)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		deliveryID := r.Header.Get("X-GitHub-Delivery")
		if deliveryID == "" || len(deliveryID) > 128 {
			http.Error(w, "invalid delivery ID", http.StatusBadRequest)
			return
		}
		event := r.Header.Get("X-GitHub-Event")
		log := log.With("delivery", deliveryID, "event", event)
		if event == "check_run" || event == "pull_request_review_comment" || event == "pull_request_review" || event == "issue_comment" {
			if len(onFollowUp) == 0 || onFollowUp[0] == nil {
				return
			}
			fu, ok, err := github.ParseFollowUpEvent(event, raw)
			if err != nil {
				log.Error("unreadable GitHub follow-up delivery", "error", err)
				http.Error(w, "invalid payload", http.StatusBadRequest)
				return
			}
			if !ok {
				return
			}
			connectionID, known, err := resolve(r.Context(), fu.InstallationID)
			if err != nil {
				log.Error("resolve GitHub connection", "error", err)
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			if !known {
				log.Warn("ignored GitHub delivery from unknown installation", "installation", fu.InstallationID)
				return
			}
			if err := onFollowUp[0](r.Context(), connectionID, deliveryID, fu); err != nil {
				log.Error("record GitHub follow-up delivery", "error", err)
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			log.Info("received follow-up event", "kind", fu.Kind, "repository", fu.Repository, "pr", fu.PRNumber)
			return
		}
		if event != "pull_request" {
			return
		}
		merged, ok, err := github.ParseMergedPullRequest(raw)
		if err != nil {
			log.Error("unreadable GitHub delivery", "error", err)
			http.Error(w, "invalid payload", http.StatusBadRequest)
			return
		}
		if !ok {
			return
		}
		connectionID, known, err := resolve(r.Context(), merged.InstallationID)
		if err != nil {
			log.Error("resolve GitHub connection", "error", err)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if !known {
			log.Warn("ignored GitHub delivery from unknown installation", "installation", merged.InstallationID)
			return
		}
		if err := receive(r.Context(), connectionID, deliveryID, merged); err != nil {
			log.Error("record GitHub delivery", "error", err)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		log.Info("pull request merged", "repository", merged.Repository, "number", merged.Number)
	})
}
