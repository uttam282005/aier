package report

import (
	"strings"
	"testing"
)

func TestFormatPilotSummary(t *testing.T) {
	outcomes := []TicketOutcome{
		{
			IssueID:              "ENG-1",
			Lifecycle:            "completed",
			Eligibility:          "delegated",
			ScopeDecision:        "proceed",
			PRNumber:             10,
			Merged:               true,
			Attempts:             2,
			FollowUps:            1,
			Clarifications:       1,
			InputTokens:          1200,
			OutputTokens:         300,
			ElapsedSeconds:       420,
			HumanCodeInvolvement: "unknown",
		},
		{
			IssueID:              "ENG-2",
			Lifecycle:            "redirected",
			Eligibility:          "delegated",
			ScopeDecision:        "redirect",
			ElapsedSeconds:       30,
			HumanCodeInvolvement: "unknown",
		},
		{
			IssueID:              "ENG-3",
			Lifecycle:            "redirected",
			Eligibility:          "delegated",
			ScopeDecision:        "incident",
			ElapsedSeconds:       15,
			HumanCodeInvolvement: "unknown",
		},
		{
			IssueID:              "ENG-4",
			Lifecycle:            "suspended",
			Eligibility:          "delegated",
			ScopeDecision:        "proceed",
			PRNumber:             11,
			Attempts:             1,
			ElapsedSeconds:       100,
			HumanCodeInvolvement: "unknown",
		},
		{
			IssueID:              "ENG-5",
			Lifecycle:            "paused",
			Eligibility:          "delegated",
			ScopeDecision:        "proceed",
			PRNumber:             12,
			Attempts:             1,
			ElapsedSeconds:       200,
			HumanCodeInvolvement: "confirmed_none",
		},
		{
			IssueID:              "ENG-6",
			Lifecycle:            "active",
			Eligibility:          "delegated",
			ScopeDecision:        "clarify",
			Clarifications:       1,
			ElapsedSeconds:       60,
			HumanCodeInvolvement: "",
		},
	}

	got := FormatPilotSummary(outcomes)
	wantSubstrings := []string{
		"| ENG-1 | completed | proceed | #10 | yes | 2 | 1 | 1 | 1200/300 | 420s | unknown |",
		"| ENG-2 | redirected | redirect | - | no |",
		"| ENG-6 | active | clarify | - | no | 0 | 0 | 1 | 0/0 | 60s | unknown |",
		"6 total",
		"1/6 merged",
		"2/6 redirected (incident=1, redirect=1)",
		"1/6 suspended",
		"1/6 paused",
		"1/6 active",
		"5/6 human_code=unknown",
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(got, want) {
			t.Errorf("summary missing %q\nfull output:\n%s", want, got)
		}
	}
}

func TestFormatPilotSummaryEmpty(t *testing.T) {
	got := FormatPilotSummary(nil)
	if !strings.Contains(got, "0 total | 0/0 merged | 0/0 redirected | 0/0 suspended | 0/0 paused | 0/0 active | 0/0 human_code=yes | 0/0 human_code=unknown") {
		t.Fatalf("unexpected empty summary:\n%s", got)
	}
}

func TestFormatPilotSummaryIdentifierAndHumanCode(t *testing.T) {
	got := FormatPilotSummary([]TicketOutcome{
		{
			IssueID:              "uuid-15",
			IssueIdentifier:      "AIR-15",
			Lifecycle:            "completed",
			ScopeDecision:        "proceed",
			PRNumber:             11,
			Merged:               true,
			HumanCodeInvolvement: "yes",
		},
	})
	if !strings.Contains(got, "| AIR-15 |") || !strings.Contains(got, "1/1 human_code=yes | 0/1 human_code=unknown") {
		t.Fatalf("unexpected summary:\n%s", got)
	}
}
