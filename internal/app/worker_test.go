package app

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/store"
)

func TestSlowJobKindsMatchLongJobs(t *testing.T) {
	if len(store.SlowJobKinds) != len(longJobs) {
		t.Fatalf("SlowJobKinds = %v, longJobs has %d entries", store.SlowJobKinds, len(longJobs))
	}
	for kind := range longJobs {
		if !slices.Contains(store.SlowJobKinds, kind) {
			t.Errorf("longJobs kind %q missing from store.SlowJobKinds", kind)
		}
	}
}

func TestWorkConcurrentDrainsOnCancel(t *testing.T) {
	a := &Intake{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.WorkConcurrent(ctx, 2, 2)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("WorkConcurrent did not exit after context cancellation")
	}
}
