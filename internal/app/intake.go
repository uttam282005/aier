// Package app coordinates durable receipt with the jobs it schedules.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/uttam282005/aier/internal/integrations/linear"
	"github.com/uttam282005/aier/internal/store"
)

const (
	ackDeadline = 8 * time.Second // inside Linear's ten-second window after session creation
	jobLease    = 30 * time.Second
	retryDelay  = 10 * time.Second // shortcut: fixed delay, add per-attempt backoff with the worker loop
)

type Intake struct {
	Store store.Store
	// shortcut: one Linear token for every connection; look it up per connection when a second workspace joins.
	Linear interface {
		Acknowledge(ctx context.Context, sessionID string) error
	}
	Log *slog.Logger
	wg  sync.WaitGroup
}

// ReceiveLinearSession commits the delivery, then acknowledges the session
// without waiting for a worker. If that attempt fails or the process stops,
// the job stays pending for a worker to retry.
func (a *Intake) ReceiveLinearSession(ctx context.Context, connectionID, deliveryID string, s linear.SessionCreated) error {
	jobID, err := a.Store.ReceiveLinearSession(ctx, connectionID, deliveryID, s)
	if err != nil || jobID == "" {
		return err
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.RunJob(jobID)
	}()
	return nil
}

// Wait blocks until immediate acknowledgements started by ReceiveLinearSession finish.
func (a *Intake) Wait() { a.wg.Wait() }

// RunJob claims one job by ID and records its outcome. It does nothing when
// the job is done, not yet due, or leased elsewhere.
func (a *Intake) RunJob(jobID string) {
	log := a.Log.With("job", jobID)
	job, ok, err := a.Store.ClaimJob(context.Background(), jobID, jobLease)
	if err != nil || !ok {
		if err != nil {
			log.Error("claim job", "error", err)
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), ackDeadline)
	runErr := a.run(ctx, job)
	cancel()

	// Record the outcome even if the provider call used up its deadline.
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if runErr != nil {
		log.Warn("job failed, will retry", "kind", job.Kind, "error", runErr)
		err = a.Store.RetryJob(ctx, job, runErr, retryDelay)
	} else {
		err = a.Store.CompleteJob(ctx, job, "ok")
	}
	if err != nil {
		log.Error("record job outcome", "error", err) // the lease expires and the job becomes claimable again
	}
}

func (a *Intake) run(ctx context.Context, job store.Job) error {
	switch job.Kind {
	case "acknowledge_session":
		var p store.AckParams
		if err := json.Unmarshal(job.Params, &p); err != nil {
			return err
		}
		return a.Linear.Acknowledge(ctx, p.SessionID)
	default:
		return fmt.Errorf("unknown job kind %q", job.Kind)
	}
}
