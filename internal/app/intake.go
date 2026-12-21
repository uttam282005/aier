// Package app coordinates durable receipt with the jobs it schedules.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uttam282005/aier/internal/integrations/linear"
	"github.com/uttam282005/aier/internal/store"
)

const (
	ackDeadline = 8 * time.Second // inside Linear's ten-second window after session creation
	jobTimeout  = 30 * time.Second
	jobLease    = time.Minute // longer than jobTimeout, so a live holder never loses its lease
	idlePoll    = time.Second
	leasePoll   = 2 * time.Second
	staleAfter  = 30 * time.Minute // Linear marks a session stale after 30 minutes without activity
)

// Linear is the tracker API the workflow uses.
type Linear interface {
	Acknowledge(ctx context.Context, sessionID string) error
	Posted(ctx context.Context, sessionID, marker string) (bool, error)
	Think(ctx context.Context, sessionID, body string) error
	Respond(ctx context.Context, sessionID, body string) error
	ReadDelegation(ctx context.Context, issueID string) (linear.Delegation, error)
	ReadActivityActor(ctx context.Context, activityID string) (string, error)
	ReadIssue(ctx context.Context, issueID string) (linear.Issue, error)
	MoveIssue(ctx context.Context, issueID, stateType string) error
}

const (
	notDelegatedReply = "I was mentioned but not delegated. Delegate this issue to me when you want me to work on it."
	projectReply      = "This issue's project isn't connected to me, so I can't work on it."
	followUpReply     = "Got your message. I act on replies only when I'm waiting for an answer, so this changes nothing. Use Stop to pause work in progress."
	stopReply         = "Nothing is running on this issue, so there is nothing to stop."
	replanThought     = "Got your reply. Planning again with it."
)

// delegationReplies answer a new delegation of an issue whose workflow does not restart.
var delegationReplies = map[string]string{
	"active":     "I'm already working on this issue. Updates go to the newest session.",
	"paused":     "This issue is paused. An operator can resume it with `aier resume`.",
	"takeover":   "A human has taken over this issue. Hand it back with `handback <suspension-id>`.",
	"completed":  "This issue is already done.",
	"cancelled":  "This issue was cancelled, so I won't work on it again.",
	"suspended":  "I already made a change for this issue and stopped; see my earlier replies. I make one pull request per issue.",
	"redirected": "I already made a change for this issue and handed it back; see my earlier replies. I make one pull request per issue.",
}

type Intake struct {
	Store     store.Store
	Linear    Linear
	LinearFor func(connectionID string) Linear // optional per-connection Linear resolver
	GitHub    CodeHost
	GitHubFor func(installationID string) CodeHost // optional per-installation GitHub resolver
	Agent     Agent
	// shortcut: one pilot repository for every ticket; map it per Linear project when a second repository joins.
	Repository      string
	MaxTicketTokens int64         // optional per-ticket token cap for follow-up runs; 0 means unlimited
	LeasePoll       time.Duration // how often long jobs verify their lease is still held; default leasePoll
	Log             *slog.Logger
	wg              sync.WaitGroup
}

func (a *Intake) linear(connectionID string) Linear {
	if a.LinearFor != nil {
		if l := a.LinearFor(connectionID); l != nil {
			return l
		}
	}
	return a.Linear
}

// GitHubClient returns the CodeHost for installationID, falling back to GitHub.
func (a *Intake) GitHubClient(installationID string) CodeHost {
	if a.GitHubFor != nil {
		if g := a.GitHubFor(installationID); g != nil {
			return g
		}
	}
	return a.GitHub
}

// ReceiveLinearSession is the ingress receiver. It commits the delivery, then
// acknowledges a new session or answers a follow-up without waiting for a
// worker. If that attempt fails or the process stops, the job stays pending for a worker.
func (a *Intake) ReceiveLinearSession(ctx context.Context, connectionID, deliveryID string, e linear.SessionEvent) error {
	receive := a.Store.ReceiveSessionCreated
	if e.Action == linear.Prompted {
		receive = a.Store.ReceiveSessionPrompted
	}
	jobID, err := receive(ctx, connectionID, deliveryID, e)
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

// Wait blocks until immediate acknowledgements and answers started by ReceiveLinearSession finish.
func (a *Intake) Wait() { a.wg.Wait() }

// RunJob claims one job by ID and runs it. It does nothing when the job is
// done, not yet due, or leased elsewhere.
func (a *Intake) RunJob(jobID string) {
	job, ok, err := a.Store.ClaimJob(context.Background(), jobID, jobLease)
	a.execute(job, ok, err)
}

// RunDue claims and runs the most urgent due job. It reports whether one ran.
func (a *Intake) RunDue(ctx context.Context) bool {
	job, ok, err := a.Store.ClaimDue(ctx, jobLease)
	a.execute(job, ok, err)
	return ok
}

// Work runs due jobs until ctx ends, polling when the queue is empty.
func (a *Intake) Work(ctx context.Context) {
	for ctx.Err() == nil {
		if a.RunDue(ctx) {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(idlePoll):
		}
	}
}

func (a *Intake) execute(job store.Job, ok bool, claimErr error) {
	if claimErr != nil {
		a.Log.Error("claim job", "error", claimErr)
	}
	if !ok {
		return
	}
	log := a.Log.With("job", job.ID, "kind", job.Kind, "attempt", job.Attempts)
	if job.WorkflowID != "" {
		log = log.With("workflow", job.WorkflowID)
	}
	timeout := jobTimeout
	if t, ok := longJobs[job.Kind]; ok {
		timeout = t
		if err := a.Store.ExtendLease(context.Background(), job, t+time.Minute); err != nil {
			log.Warn("extend lease", "error", err)
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var leaseLost atomic.Bool
	if _, ok := longJobs[job.Kind]; ok {
		done := make(chan struct{})
		stopped := make(chan struct{})
		interval := a.LeasePoll
		if interval <= 0 {
			interval = leasePoll
		}
		go func() {
			defer close(stopped)
			a.watchLease(ctx, done, job, interval, &leaseLost, cancel)
		}()
		defer func() {
			close(done)
			<-stopped
		}()
	}
	err := a.run(ctx, job)
	if err == nil {
		return
	}
	if errors.Is(err, store.ErrLeaseLost) || leaseLost.Load() {
		log.Warn("job lease lost; stopped")
		return
	}
	if errors.Is(err, store.ErrInstallationPaused) {
		log.Info("installation paused; deferring job")
		if err := a.Store.DeferJob(ctx, job, 10*time.Second); err != nil {
			log.Error("defer paused job", "error", err)
		}
		return
	}
	var p store.SessionParams
	if json.Unmarshal(job.Params, &p) == nil {
		if handled, herr := a.handleRevokedError(ctx, job, p, err); handled {
			if herr != nil {
				log.Error("record revoked connection blocker", "error", herr)
				if rerr := a.Store.RetryJob(ctx, job, herr, backoff(job.Attempts)); rerr != nil {
					log.Error("record job retry", "error", rerr)
				}
			}
			return
		}
	}
	delay := retryDelay(job.Attempts, err)
	log.Warn("job failed, will retry", "error", err, "retry_in", delay)
	if err := a.Store.RetryJob(ctx, job, err, delay); err != nil {
		log.Error("record job retry", "error", err) // the lease expires and the job becomes claimable again
	}
}

const maxRetryDelay = 10 * time.Minute

func retryDelay(attempts int, err error) time.Duration {
	delay := backoff(attempts)
	var rl interface{ RetryAfter() time.Duration }
	if errors.As(err, &rl) {
		if d := rl.RetryAfter(); d > delay {
			delay = d
		}
	}
	if delay > maxRetryDelay {
		delay = maxRetryDelay
	}
	return delay
}

// postOnce posts body to Linear via post, checking Posted first on retries so
// a lost HTTP response never produces duplicate messages.
func (a *Intake) postOnce(ctx context.Context, job store.Job, p store.SessionParams, post func(context.Context, string, string) error, body string) error {
	if job.Attempts > 1 {
		posted, err := a.linear(p.ConnectionID).Posted(ctx, p.SessionID, body)
		if err != nil {
			return err
		}
		if posted {
			return nil
		}
	}
	return post(ctx, p.SessionID, body)
}

// watchLease cancels ctx promptly when a pause or cancel clears the job's
// lease, so a running coding container is killed instead of running to completion.
func (a *Intake) watchLease(ctx context.Context, done <-chan struct{}, job store.Job, interval time.Duration, leaseLost *atomic.Bool, cancel context.CancelFunc) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-ctx.Done():
			return
		case <-t.C:
			held, err := a.Store.LeaseHeld(ctx, job)
			if err == nil && !held {
				leaseLost.Store(true)
				cancel()
				return
			}
		}
	}
}

// backoff doubles from ten seconds up to an hour.
func backoff(attempts int) time.Duration {
	d := 10 * time.Second
	for i := 1; i < attempts && d < time.Hour; i++ {
		d *= 2
	}
	return min(d, time.Hour)
}

func (a *Intake) run(ctx context.Context, job store.Job) error {
	var p store.SessionParams
	if err := json.Unmarshal(job.Params, &p); err != nil {
		return err
	}
	switch job.Kind {
	case "acknowledge_session":
		return a.acknowledge(ctx, job, p)
	case "assess_session":
		return a.assess(ctx, job, p)
	case "answer_prompt":
		return a.answer(ctx, job, p)
	case "plan_change":
		return a.plan(ctx, job, p)
	case "run_attempt":
		return a.attempt(ctx, job, p)
	case "run_followup":
		return a.followUp(ctx, job, p)
	case "publish_change":
		return a.publish(ctx, job, p)
	case "watch_pull_request":
		return a.watch(ctx, job, p)
	case "complete_change":
		return a.completeChange(ctx, job, p)
	case "pause_change":
		return a.halt(ctx, job, p, "Paused")
	case "takeover_change":
		return a.halt(ctx, job, p, "Taken over")
	case "cancel_change":
		return a.halt(ctx, job, p, "Cancelled")
	case "resume_change":
		return a.resumeNote(ctx, job, p)
	default:
		return fmt.Errorf("unknown job kind %q", job.Kind)
	}
}

func (a *Intake) acknowledge(ctx context.Context, job store.Job, p store.SessionParams) error {
	if job.Age > staleAfter {
		// Too late to tell Linear the agent is present; assess the issue anyway.
		a.Log.Warn("skipped stale acknowledgement", "job", job.ID, "age", job.Age)
		return a.Store.CompleteAcknowledgement(ctx, job, p)
	}
	ackCtx, cancel := context.WithTimeout(ctx, ackDeadline)
	defer cancel()
	// A retry may follow a lost response, so check before posting again.
	lc := a.linear(p.ConnectionID)
	done := false
	if job.Attempts > 1 {
		var err error
		if done, err = lc.Posted(ackCtx, p.SessionID, linear.AckBody); err != nil {
			return err
		}
	}
	if !done {
		if err := lc.Acknowledge(ackCtx, p.SessionID); err != nil {
			return err
		}
	}
	return a.Store.CompleteAcknowledgement(ctx, job, p)
}

// assess decides whether intake may work on the issue: it must be delegated
// to this app, in an allowed project. Mentions and other projects get a reply.
func (a *Intake) assess(ctx context.Context, job store.Job, p store.SessionParams) error {
	lc := a.linear(p.ConnectionID)
	d, err := lc.ReadDelegation(ctx, p.IssueID)
	if err != nil {
		return err
	}
	eligibility, reply := "delegated", ""
	if !d.Delegated() {
		eligibility, reply = "not_delegated", notDelegatedReply
	} else if allowed, err := a.Store.ProjectAllowed(ctx, p.ConnectionID, d.ProjectID); err != nil {
		return err
	} else if !allowed {
		eligibility, reply = "project_not_allowed", projectReply
	} else if lifecycle, changed, err := a.Store.WorkflowState(ctx, job.WorkflowID); err != nil {
		return err
	} else if restarts := lifecycle == "intake" || ((lifecycle == "suspended" || lifecycle == "redirected") && !changed); !restarts {
		reply = delegationReplies[lifecycle]
	}
	if reply != "" {
		if err := a.postOnce(ctx, job, p, lc.Respond, reply); err != nil {
			return err
		}
	}
	return a.Store.CompleteAssessment(ctx, job, p, eligibility)
}

// answer replies to a follow-up message. A reply older than Linear's stale
// window is skipped, like a late acknowledgement.
func (a *Intake) answer(ctx context.Context, job store.Job, p store.SessionParams) error {
	if job.Age > staleAfter {
		a.Log.Warn("skipped stale answer", "job", job.ID, "age", job.Age)
	} else {
		if !p.Stop {
			if cmd, ok := ParseCommand(p.Body); ok {
				return a.handleCommand(ctx, job, p, cmd)
			}
		}
		lc := a.linear(p.ConnectionID)
		post, reply := lc.Respond, followUpReply
		switch {
		case p.Stop:
			reply = stopReply
		case p.Replan: // a thought, so the session stays active while the plan runs
			post, reply = lc.Think, replanThought
		}
		if err := a.postOnce(ctx, job, p, post, reply); err != nil {
			return err
		}
	}
	return a.Store.CompleteAnswer(ctx, job)
}
