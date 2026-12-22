package setup

import (
	"fmt"
	"strings"
)

// CheckStatus is the outcome of a single preflight check.
type CheckStatus string

const (
	StatusOK   CheckStatus = "OK"
	StatusWarn CheckStatus = "WARN"
	StatusFail CheckStatus = "FAIL"
)

// CheckResult captures one doctor or repo-health check line.
type CheckResult struct {
	Name   string
	Status CheckStatus
	Detail string
}

// FormatChecks renders check results and reports whether any check failed.
func FormatChecks(results []CheckResult) (output string, failed bool) {
	var b strings.Builder
	for _, r := range results {
		if r.Status == StatusFail {
			failed = true
		}
		fmt.Fprintf(&b, "[%-4s] %s: %s\n", r.Status, r.Name, r.Detail)
	}
	return b.String(), failed
}
