package app

import (
	"strings"
	"testing"
)

func TestParseCommand(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want Command
		ok   bool
	}{
		{"pause", "pause", Command{Verb: "pause"}, true},
		{"PAUSE with whitespace and extra lines", "  PAUSE  \nplease stop for a moment", Command{Verb: "pause"}, true},
		{"cancel", "Cancel", Command{Verb: "cancel"}, true},
		{"takeover", "`takeover`", Command{Verb: "takeover"}, true},
		{"resume with uuid", "resume 11111111-1111-4111-8111-111111111111", Command{Verb: "resume", Arg: "11111111-1111-4111-8111-111111111111"}, true},
		{"handback backticked", "`handback abc-123`", Command{Verb: "handback", Arg: "abc-123"}, true},
		{"approve uppercase verb", "APPROVE appr-42", Command{Verb: "approve", Arg: "appr-42"}, true},
		{"empty", "   ", Command{}, false},
		{"prose", "Please pause this later", Command{}, false},
		{"resume missing id", "resume", Command{}, false},
		{"handback missing id", "handback", Command{}, false},
		{"approve missing id", "approve", Command{}, false},
		{"extra arg on pause", "pause now", Command{}, false},
		{"extra arg on approve", "approve id extra", Command{}, false},
		{"unknown verb", "restart id", Command{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseCommand(tc.body)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("ParseCommand(%q) = (%+v, %t), want (%+v, %t)", tc.body, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestClassifyConsequential(t *testing.T) {
	for _, tc := range []struct {
		name     string
		patch    string
		wantOK   bool
		wantKind string
	}{
		{
			name:   "routine code change",
			patch:  "diff --git a/internal/foo.go b/internal/foo.go\n--- a/internal/foo.go\n+++ b/internal/foo.go\n-return 1\n+return 2\n",
			wantOK: false,
		},
		{
			name:   "additive migration with updated_at column",
			patch:  "diff --git a/migrations/0011_notes.sql b/migrations/0011_notes.sql\n+++ b/migrations/0011_notes.sql\n+CREATE TABLE notes (id uuid PRIMARY KEY, updated_at timestamptz NOT NULL DEFAULT now());\n",
			wantOK: false,
		},
		{
			name:   "migration comment mentioning DROP",
			patch:  "diff --git a/migrations/0011_notes.sql b/migrations/0011_notes.sql\n+++ b/migrations/0011_notes.sql\n+-- do not DROP tables here\n+CREATE TABLE notes (id uuid PRIMARY KEY);\n",
			wantOK: false,
		},
		{
			name:     "migration with DELETE",
			patch:    "diff --git a/migrations/0011_cleanup.sql b/migrations/0011_cleanup.sql\n+++ b/migrations/0011_cleanup.sql\n+DELETE FROM sessions WHERE expired_at < now();\n",
			wantOK:   true,
			wantKind: "data_migration",
		},
		{
			name:     "migration with DROP TABLE",
			patch:    "diff --git a/migrations/0011_drop.sql b/migrations/0011_drop.sql\n+++ b/migrations/0011_drop.sql\n+DROP TABLE legacy_items;\n",
			wantOK:   true,
			wantKind: "data_migration",
		},
		{
			name:     "migration with TRUNCATE",
			patch:    "diff --git a/migrations/0011_trunc.sql b/migrations/0011_trunc.sql\n+++ b/migrations/0011_trunc.sql\n+TRUNCATE TABLE cache;\n",
			wantOK:   true,
			wantKind: "data_migration",
		},
		{
			name:     "migration with ALTER TABLE DROP",
			patch:    "diff --git a/migrations/0011_alter.sql b/migrations/0011_alter.sql\n+++ b/migrations/0011_alter.sql\n+ALTER TABLE users DROP COLUMN legacy_flag;\n",
			wantOK:   true,
			wantKind: "data_migration",
		},
		{
			name:     "migration with UPDATE",
			patch:    "diff --git a/migrations/0011_backfill.sql b/migrations/0011_backfill.sql\n+++ b/migrations/0011_backfill.sql\n+UPDATE users SET role = 'member' WHERE role IS NULL;\n",
			wantOK:   true,
			wantKind: "data_migration",
		},
		{
			name:     "sql REVOKE",
			patch:    "diff --git a/db/grants.sql b/db/grants.sql\n+++ b/db/grants.sql\n+REVOKE SELECT ON secrets FROM readonly;\n",
			wantOK:   true,
			wantKind: "access_change",
		},
		{
			name:     "sql DROP POLICY",
			patch:    "diff --git a/migrations/0011_rls.sql b/migrations/0011_rls.sql\n+++ b/migrations/0011_rls.sql\n+DROP POLICY users_read ON users;\n",
			wantOK:   true,
			wantKind: "access_change",
		},
		{
			name:     "auth file deletion",
			patch:    "diff --git a/internal/auth/check.go b/internal/auth/check.go\n--- a/internal/auth/check.go\n+++ b/internal/auth/check.go\n-if !user.IsAdmin { return errDenied }\n",
			wantOK:   true,
			wantKind: "breaking_or_access_change",
		},
		{
			name:   "auth file addition only",
			patch:  "diff --git a/internal/auth/check.go b/internal/auth/check.go\n+++ b/internal/auth/check.go\n+func Helper() {}\n",
			wantOK: false,
		},
		{
			name:     "rbac file deletion",
			patch:    "diff --git a/config/rbac.yaml b/config/rbac.yaml\n--- a/config/rbac.yaml\n+++ b/config/rbac.yaml\n-role: admin\n",
			wantOK:   true,
			wantKind: "breaking_or_access_change",
		},
		{
			name:     "schema file deletion",
			patch:    "diff --git a/api/schema.graphql b/api/schema.graphql\n--- a/api/schema.graphql\n+++ b/api/schema.graphql\n-legacyField: String\n",
			wantOK:   true,
			wantKind: "breaking_or_access_change",
		},
		{
			name:     "permissions file deletion",
			patch:    "diff --git a/internal/permissions/rules.go b/internal/permissions/rules.go\n--- a/internal/permissions/rules.go\n+++ b/internal/permissions/rules.go\n-allowWrite = true\n",
			wantOK:   true,
			wantKind: "breaking_or_access_change",
		},
		{
			name:     "mnemonic prefix migration DROP TABLE",
			patch:    "diff --git c/backend/migrations/999_drop.sql i/backend/migrations/999_drop.sql\n+++ i/backend/migrations/999_drop.sql\n+DROP TABLE IF EXISTS tmp;\n",
			wantOK:   true,
			wantKind: "data_migration",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind, reason, ok := ClassifyConsequential(tc.patch)
			if ok != tc.wantOK {
				t.Fatalf("ok = %t (kind=%q, reason=%q), want %t", ok, kind, reason, tc.wantOK)
			}
			if tc.wantOK && (kind != tc.wantKind || reason == "") {
				t.Fatalf("got (%q, %q), want kind %q with non-empty reason", kind, reason, tc.wantKind)
			}
			if strings.Contains(reason, "i/backend/") {
				t.Fatalf("mnemonic prefix leaked into reason: %q", reason)
			}
		})
	}
}
