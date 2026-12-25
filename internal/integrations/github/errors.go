package github

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrRevoked reports that the GitHub App credentials or installation appear
// revoked, suspended, or uninstalled.
var ErrRevoked = errors.New("GitHub App connection is revoked or unauthorized")

// IsRevoked reports whether err represents a revoked or unauthorized GitHub App connection.
func IsRevoked(err error) bool {
	return errors.Is(err, ErrRevoked)
}

// isRevokedStatus reports whether an HTTP status and message indicate revoked
// or suspended credentials.
func isRevokedStatus(statusCode int, msg string) bool {
	if statusCode == http.StatusUnauthorized {
		return true
	}
	if statusCode == http.StatusForbidden {
		lower := strings.ToLower(msg)
		return strings.Contains(lower, "suspended") || strings.Contains(lower, "revoked")
	}
	return false
}

// apiError preserves the HTTP status code from a GitHub API response without
// ever holding tokens or private key contents.
type apiError struct {
	Method     string
	Path       string
	Status     string
	Code       int
	Message    string
	RetryDelay time.Duration
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitHub %s %s: %s %s", e.Method, e.Path, e.Status, e.Message)
}

// RetryAfter implements the optional retry-delay interface checked by workers.
func (e *apiError) RetryAfter() time.Duration { return e.RetryDelay }

func parseRetryDelay(statusCode int, hdr http.Header, now time.Time) time.Duration {
	if statusCode != http.StatusTooManyRequests &&
		!(statusCode == http.StatusForbidden && hdr.Get("X-RateLimit-Remaining") == "0") {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(hdr.Get("Retry-After"))); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if epoch, err := strconv.ParseInt(strings.TrimSpace(hdr.Get("X-RateLimit-Reset")), 10, 64); err == nil {
		if d := time.Unix(epoch, 0).Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

func (e *apiError) Unwrap() error {
	if isRevokedStatus(e.Code, e.Message) {
		return ErrRevoked
	}
	return nil
}

// isRevokedTokenErr reports whether an error from the installation access token
// endpoint means the App or installation is revoked, suspended, or uninstalled.
func isRevokedTokenErr(err error) bool {
	if errors.Is(err, ErrRevoked) {
		return true
	}
	ae, ok := errors.AsType[*apiError](err)
	return ok && (ae.Code == http.StatusForbidden || ae.Code == http.StatusNotFound)
}
