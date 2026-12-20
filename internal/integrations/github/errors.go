package github

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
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
	Method  string
	Path    string
	Status  string
	Code    int
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("GitHub %s %s: %s %s", e.Method, e.Path, e.Status, e.Message)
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
	var ae *apiError
	return errors.As(err, &ae) && (ae.Code == http.StatusForbidden || ae.Code == http.StatusNotFound)
}
