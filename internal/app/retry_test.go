package app

import (
	"errors"
	"testing"
	"time"
)

type fakeRateLimitErr time.Duration

func (e fakeRateLimitErr) Error() string             { return "rate limited" }
func (e fakeRateLimitErr) RetryAfter() time.Duration { return time.Duration(e) }

func TestRetryDelayHonorsRetryAfter(t *testing.T) {
	if got := retryDelay(1, errors.New("boom")); got != backoff(1) {
		t.Fatalf("normal error delay = %v, want %v", got, backoff(1))
	}
	if got := retryDelay(1, fakeRateLimitErr(2*time.Minute)); got != 2*time.Minute {
		t.Fatalf("rate limit delay = %v, want 2m", got)
	}
	if got := retryDelay(1, fakeRateLimitErr(time.Hour)); got != maxRetryDelay {
		t.Fatalf("capped delay = %v, want %v", got, maxRetryDelay)
	}
}
