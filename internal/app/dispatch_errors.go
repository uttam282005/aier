package app

import (
	"context"

	"github.com/uttam282005/aier/internal/integrations/github"
	"github.com/uttam282005/aier/internal/store"
)

const revokedConnectionReply = "The GitHub App connection appears revoked or suspended, so I stopped without sending writes. Ask a maintainer to restore the GitHub App installation and try again."

// handleRevokedError stops the workflow with a blocker reply when err indicates
// a revoked or suspended GitHub App connection. It returns (true, stopErr) when
// it handled the error by stopping the workflow, (false, err) when the job has
// no workflow to suspend, and (false, nil) for non-revoked errors.
func (a *Intake) handleRevokedError(ctx context.Context, job store.Job, p store.SessionParams, err error) (bool, error) {
	if !github.IsRevoked(err) {
		return false, nil
	}
	if job.WorkflowID != "" {
		return true, a.stop(ctx, job, p, "connection_revoked", revokedConnectionReply)
	}
	if a.Log != nil {
		a.Log.Error("GitHub App connection revoked on job without workflow", "job", job.ID, "kind", job.Kind, "error", err)
	}
	return false, err
}
