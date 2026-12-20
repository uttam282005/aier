package ingress

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/uttam282005/aier/internal/report"
)

func TestMetricsOK(t *testing.T) {
	want := report.Metrics{
		PendingJobs:          3,
		OverdueJobs:          1,
		OldestPendingSeconds: 42.5,
		FailedJobCount:       1,
		AvgAckSeconds:        1.2,
		MaxAckSeconds:        2.4,
		WorkflowsByLifecycle: map[string]int{"active": 2, "completed": 1},
		AttemptsByKind:       map[string]int{"initial": 2, "ci_fix": 1},
		InputTokens:          500,
		OutputTokens:         120,
	}
	h := Metrics(func(context.Context) (report.Metrics, error) {
		return want, nil
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("content-type = %q, want application/json; charset=utf-8", ct)
	}
	var got report.Metrics
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if got.PendingJobs != want.PendingJobs || got.OverdueJobs != want.OverdueJobs ||
		got.FailedJobCount != want.FailedJobCount || got.InputTokens != want.InputTokens ||
		got.OutputTokens != want.OutputTokens || got.WorkflowsByLifecycle["active"] != 2 ||
		got.AttemptsByKind["ci_fix"] != 1 {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestMetricsError(t *testing.T) {
	h := Metrics(func(context.Context) (report.Metrics, error) {
		return report.Metrics{}, errors.New("db down")
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestMetricsMethodNotAllowed(t *testing.T) {
	h := Metrics(func(context.Context) (report.Metrics, error) {
		t.Fatal("loader must not be called for POST")
		return report.Metrics{}, nil
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/metrics", nil)
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}
