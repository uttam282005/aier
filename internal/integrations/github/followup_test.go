package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseFollowUpEvent(t *testing.T) {
	t.Run("failed check_run", func(t *testing.T) {
		raw := []byte(`{"action":"completed","check_run":{"id":42,"name":"ci","head_sha":"abc123","conclusion":"failure",
			"details_url":"https://github.com/o/r/runs/42","output":{"title":"Tests failed","summary":"1 failed"},
			"pull_requests":[{"number":7}]},"repository":{"full_name":"o/r"},"installation":{"id":99}}`)
		f, ok, err := ParseFollowUpEvent("check_run", raw)
		if err != nil || !ok || f.Kind != "ci_fix" || f.PRNumber != 7 || f.HeadSHA != "abc123" ||
			f.ExternalID != "42:abc123" || !strings.Contains(f.Context, "Tests failed") {
			t.Fatalf("got %+v ok=%t err=%v", f, ok, err)
		}
	})

	t.Run("cancelled or passing check_run ignored", func(t *testing.T) {
		for _, c := range []string{"success", "cancelled"} {
			raw := []byte(`{"action":"completed","check_run":{"id":42,"name":"ci","head_sha":"abc","conclusion":"` + c + `"},
				"repository":{"full_name":"o/r"},"installation":{"id":99}}`)
			if _, ok, err := ParseFollowUpEvent("check_run", raw); err != nil || ok {
				t.Fatalf("conclusion %s: ok=%t err=%v; want ignored", c, ok, err)
			}
		}
	})

	t.Run("review comment reply uses parent comment ID", func(t *testing.T) {
		raw := []byte(`{"action":"created","comment":{"id":202,"in_reply_to_id":101,"commit_id":"oldsha","path":"a.go",
			"body":"Please handle nil.","user":{"login":"alice","type":"User"}},
			"pull_request":{"number":7,"head":{"sha":"newsha"}},"repository":{"full_name":"o/r"},"installation":{"id":99}}`)
		f, ok, err := ParseFollowUpEvent("pull_request_review_comment", raw)
		if err != nil || !ok || f.Kind != "review_fix" || f.CommentID != 101 || f.ExternalID != "202" ||
			f.HeadSHA != "newsha" || f.Path != "a.go" || f.Author != "alice" {
			t.Fatalf("got %+v ok=%t err=%v", f, ok, err)
		}
	})

	t.Run("bot review comment ignored", func(t *testing.T) {
		raw := []byte(`{"action":"created","comment":{"id":203,"body":"Done.","user":{"login":"aier-bot[bot]","type":"Bot"}},
			"pull_request":{"number":7,"head":{"sha":"sha"}},"repository":{"full_name":"o/r"},"installation":{"id":99}}`)
		if _, ok, err := ParseFollowUpEvent("pull_request_review_comment", raw); err != nil || ok {
			t.Fatalf("bot comment: ok=%t err=%v; want ignored", ok, err)
		}
	})

	t.Run("pull_request_review commented and changes_requested", func(t *testing.T) {
		for _, state := range []string{"commented", "CHANGES_REQUESTED"} {
			raw := []byte(`{"action":"submitted","review":{"id":501,"state":"` + state + `","body":"Add comments above tests.","commit_id":"c1","user":{"login":"alice","type":"User"}},
				"pull_request":{"number":9,"head":{"sha":"h9"}},"repository":{"full_name":"o/r"},"installation":{"id":99}}`)
			f, ok, err := ParseFollowUpEvent("pull_request_review", raw)
			if err != nil || !ok || f.Kind != "review_fix" || f.ExternalID != "review:501" || f.CommentID != 0 || f.PRNumber != 9 || f.HeadSHA != "h9" {
				t.Fatalf("state %s: got %+v ok=%t err=%v", state, f, ok, err)
			}
		}
		for _, bad := range []string{
			`{"action":"submitted","review":{"id":502,"state":"approved","body":"LGTM","user":{"login":"alice","type":"User"}},"pull_request":{"number":9,"head":{"sha":"h9"}},"repository":{"full_name":"o/r"},"installation":{"id":99}}`,
			`{"action":"submitted","review":{"id":503,"state":"commented","body":"  ","user":{"login":"alice","type":"User"}},"pull_request":{"number":9,"head":{"sha":"h9"}},"repository":{"full_name":"o/r"},"installation":{"id":99}}`,
			`{"action":"submitted","review":{"id":504,"state":"commented","body":"hi","user":{"login":"bot[bot]","type":"Bot"}},"pull_request":{"number":9,"head":{"sha":"h9"}},"repository":{"full_name":"o/r"},"installation":{"id":99}}`,
		} {
			if _, ok, err := ParseFollowUpEvent("pull_request_review", []byte(bad)); err != nil || ok {
				t.Fatalf("expected ignored for %s: ok=%t err=%v", bad, ok, err)
			}
		}
	})
}

func TestReviewThreadAPI(t *testing.T) {
	var paths []string
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.URL.Path == "/app/installations/1/access_tokens" {
			io.WriteString(w, `{"token":"tok","expires_at":"2099-01-01T00:00:00Z"}`)
			return
		}
		if r.URL.Path == "/graphql" {
			raw, _ := io.ReadAll(r.Body)
			queries = append(queries, string(raw))
			if strings.Contains(string(raw), "resolveReviewThread") {
				io.WriteString(w, `{"data":{"resolveReviewThread":{"thread":{"isResolved":true}}}}`)
				return
			}
			io.WriteString(w, `{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[
				{"id":"PRRT_1","comments":{"nodes":[{"databaseId":101}]}}
			]}}}}}`)
			return
		}
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		if body["body"] != "Fixed in new commit." {
			t.Errorf("reply body = %q", body["body"])
		}
		io.WriteString(w, `{}`)
	}))
	defer srv.Close()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{ID: "1", Key: key, InstallationID: "1", API: srv.URL, HTTP: srv.Client()}
	ctx := context.Background()
	if err := app.ReplyToReviewComment(ctx, "o/r", 7, 101, "Fixed in new commit."); err != nil {
		t.Fatal(err)
	}
	id, found, err := app.FindReviewThread(ctx, "o/r", 7, 101)
	if err != nil || !found || id != "PRRT_1" {
		t.Fatalf("FindReviewThread = %q %t %v", id, found, err)
	}
	if err := app.ResolveReviewThread(ctx, id); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(paths, ","), "POST /repos/o/r/pulls/7/comments/101/replies") {
		t.Fatalf("paths = %v", paths)
	}
	if len(queries) != 2 || !strings.Contains(queries[1], "resolveReviewThread") {
		t.Fatalf("queries = %v", queries)
	}
}

func TestGetReviewStatusAndRequestReviewers(t *testing.T) {
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations/1/access_tokens":
			io.WriteString(w, `{"token":"tok","expires_at":"2099-01-01T00:00:00Z"}`)
		case "/graphql":
			io.WriteString(w, `{"data":{"repository":{"pullRequest":{
				"reviewDecision":"REVIEW_REQUIRED",
				"author":{"login":"aier-github-test"},
				"reviewThreads":{"nodes":[
					{"isResolved":true,"comments":{"nodes":[
						{"author":{"__typename":"User","login":"alice"}},
						{"author":{"__typename":"Bot","login":"aier-github-test[bot]"}}
					]}}
				]},
				"reviews":{"nodes":[
					{"author":{"__typename":"User","login":"alice"}},
					{"author":{"__typename":"User","login":"bob"}},
					{"author":{"__typename":"User","login":"aier-github-test"}}
				]}
			}}}}`)
		case "/repos/o/r/pulls/9/requested_reviewers":
			var body struct{ Reviewers []string }
			json.NewDecoder(r.Body).Decode(&body)
			requested = body.Reviewers
			io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	app := &App{ID: "1", Key: key, InstallationID: "1", API: srv.URL, HTTP: srv.Client()}
	ctx := context.Background()
	st, err := app.GetReviewStatus(ctx, "o/r", 9)
	if err != nil {
		t.Fatal(err)
	}
	if !st.AllResolved || !st.ReviewRequired || strings.Join(st.Reviewers, ",") != "alice,bob" {
		t.Fatalf("status = %+v; want allResolved, reviewRequired, [alice bob]", st)
	}
	if err := app.RequestReviewers(ctx, "o/r", 9, st.Reviewers); err != nil {
		t.Fatal(err)
	}
	if strings.Join(requested, ",") != "alice,bob" {
		t.Fatalf("requested = %v; want [alice bob]", requested)
	}
}

func TestParseIssueCommentFollowUp(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		wantOK bool
	}{
		{
			name:   "PR comment invoking /aier",
			body:   `{"action":"created","installation":{"id":7},"repository":{"full_name":"o/r"},"issue":{"number":18,"pull_request":{}},"comment":{"id":99,"body":"/aier create a separate system-design file","user":{"login":"alice","type":"User"}}}`,
			wantOK: true,
		},
		{
			name:   "PR comment without invocation",
			body:   `{"action":"created","installation":{"id":7},"repository":{"full_name":"o/r"},"issue":{"number":18,"pull_request":{}},"comment":{"id":100,"body":"looks good","user":{"login":"alice","type":"User"}}}`,
			wantOK: false,
		},
		{
			name:   "PR comment mentioning @aier does not trigger",
			body:   `{"action":"created","installation":{"id":7},"repository":{"full_name":"o/r"},"issue":{"number":18,"pull_request":{}},"comment":{"id":103,"body":"@aier hi","user":{"login":"alice","type":"User"}}}`,
			wantOK: false,
		},
		{
			name:   "plain issue comment invoking /aier",
			body:   `{"action":"created","installation":{"id":7},"repository":{"full_name":"o/r"},"issue":{"number":18},"comment":{"id":101,"body":"/aier hi","user":{"login":"alice","type":"User"}}}`,
			wantOK: false,
		},
		{
			name:   "bot PR comment invoking /aier",
			body:   `{"action":"created","installation":{"id":7},"repository":{"full_name":"o/r"},"issue":{"number":18,"pull_request":{}},"comment":{"id":102,"body":"/aier preview ready","user":{"login":"vercel[bot]","type":"Bot"}}}`,
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, ok, err := ParseFollowUpEvent("issue_comment", []byte(tc.body))
			if err != nil {
				t.Fatalf("err=%v", err)
			}
			if ok != tc.wantOK {
				t.Fatalf("ok=%t, want %t (f=%+v)", ok, tc.wantOK, f)
			}
			if ok && (f.Kind != "review_fix" || f.PRNumber != 18 || f.ExternalID != "ic:99" || f.CommentID != 0) {
				t.Fatalf("unexpected follow-up: %+v", f)
			}
		})
	}
}
