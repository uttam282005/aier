package app

import "testing"

func TestTouchesPrivilegedConfig(t *testing.T) {
	cases := []struct {
		patch string
		want  bool
	}{
		{"diff --git a/internal/foo.go b/internal/foo.go\n", false},
		{"diff --git a/.github/workflows/ci.yml b/.github/workflows/ci.yml\n", true},
		{"diff --git a/.github/actions/deploy/action.yml b/.github/actions/deploy/action.yml\n", true},
		{"diff --git a/CODEOWNERS b/CODEOWNERS\n", true},
		{"diff --git a/.github/CODEOWNERS b/.github/CODEOWNERS\n", true},
		{"diff --git a/renovate.json b/renovate.json\n", true},
		{"diff --git a/.gitlab-ci.yml b/.gitlab-ci.yml\n", true},
		{"diff --git c/.github/workflows/ci.yml i/.github/workflows/ci.yml\n", true},
		{"diff --git a/docs/ci.md b/docs/ci.md\n+mention .github/workflows/ci.yml\n", false},
	}
	for _, tc := range cases {
		_, got := touchesPrivilegedConfig(tc.patch)
		if got != tc.want {
			t.Errorf("touchesPrivilegedConfig(%q) = %t; want %t", tc.patch, got, tc.want)
		}
	}
}
