package app

import (
	"context"
	"sync"
	"time"

	"github.com/uttam282005/aier/internal/store"
)

// RunDueIn claims and runs the most urgent due job whose kind is in kinds.
// It reports whether one ran.
func (a *Intake) RunDueIn(ctx context.Context, kinds []string) bool {
	job, ok, err := a.Store.ClaimDueIn(ctx, jobLease, kinds)
	a.execute(job, ok, err)
	return ok
}

// RunDueExcluding claims and runs the most urgent due job whose kind is not in kinds.
// It reports whether one ran.
func (a *Intake) RunDueExcluding(ctx context.Context, kinds []string) bool {
	job, ok, err := a.Store.ClaimDueExcluding(ctx, jobLease, kinds)
	a.execute(job, ok, err)
	return ok
}

// WorkConcurrent runs fast and slow job lanes concurrently until ctx is canceled,
// then waits for all lane goroutines to finish their in-flight job.
func (a *Intake) WorkConcurrent(ctx context.Context, fastWorkers, slowWorkers int) {
	var wg sync.WaitGroup
	for range fastWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.workLane(ctx, func(ctx context.Context) bool {
				return a.RunDueExcluding(ctx, store.SlowJobKinds)
			})
		}()
	}
	for range slowWorkers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a.workLane(ctx, func(ctx context.Context) bool {
				return a.RunDueIn(ctx, store.SlowJobKinds)
			})
		}()
	}
	wg.Wait()
}

func (a *Intake) workLane(ctx context.Context, runOne func(context.Context) bool) {
	for ctx.Err() == nil {
		if runOne(ctx) {
			continue
		}
		select {
		case <-ctx.Done():
		case <-time.After(idlePoll):
		}
	}
}
