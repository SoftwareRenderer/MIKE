package exec

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/crypto"
	"mike/backend/git"
	"mike/backend/httputil"
	"mike/backend/types"
)

func draftPRBox(t *testing.T) *crypto.Box {
	t.Helper()
	box, err := crypto.New("draft-pr-test-passphrase", bytes.Repeat([]byte("g"), crypto.SaltSize))
	if err != nil {
		t.Fatalf("derive a box: %v", err)
	}
	return box
}

// draftCall answers the draft's one HTTP call through the client named, which is how a test dials its own
// address — the egress client the production opener builds refuses a loopback one.
func draftCall(client *http.Client) outboundCall {
	return func(ctx context.Context, r httputil.OutboundRequest) (*httputil.OutboundAnswer, error) {
		return httputil.DoOutboundWith(ctx, client, r)
	}
}

// TestGitHubOpenDraftAsksForADraft: the call is a POST to the repository the remote named, carrying the
// branch pair, the title and body, and draft true — with the stored token as its only credential, at the API
// address the remote's own host answers for.
func TestGitHubOpenDraftAsksForADraft(t *testing.T) {
	for _, tt := range []struct{ name, apiBase, wantPath string }{
		{"github.com", "", "/repos/acme/widgets/pulls"},
		{"an enterprise server", "/api/v3", "/api/v3/repos/acme/widgets/pulls"},
	} {
		var got *http.Request
		var body map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"html_url":"https://github.com/acme/widgets/pull/7"}`))
		}))
		defer srv.Close()

		t.Run(tt.name, func(t *testing.T) {
			opened, err := githubPullRequests{call: draftCall(srv.Client())}.OpenDraft(context.Background(), "ghp_token", PullRequest{
				APIBase: srv.URL + tt.apiBase,
				Owner:   "acme", Repo: "widgets", Title: "Add the thing", Body: "what the thread said",
				Head: "task/publish", Base: "main",
			})
			if err != nil {
				t.Fatalf("OpenDraft: %v", err)
			}
			if opened != "https://github.com/acme/widgets/pull/7" {
				t.Errorf("the draft's address came back as %q", opened)
			}
			if got.Method != http.MethodPost || got.URL.Path != tt.wantPath {
				t.Errorf("the call was %s %s, want a POST to %s", got.Method, got.URL.Path, tt.wantPath)
			}
			if got.Header.Get("Authorization") != "Bearer ghp_token" {
				t.Errorf("the credential arrived as %q", got.Header.Get("Authorization"))
			}
			if got.Header.Get("X-GitHub-Api-Version") == "" {
				t.Error("the call pinned no REST revision")
			}
			if body["draft"] != true {
				t.Errorf("the draft flag is %v, want true", body["draft"])
			}
			if body["head"] != "task/publish" || body["base"] != "main" || body["title"] != "Add the thing" {
				t.Errorf("the pull request was built from %v", body)
			}
		})
	}
}

// TestGitHubOpenDraftRefusesAnUnnamedServer: the opener picks no destination of its own, so a pull request
// with no API address is refused before anything is dialled.
func TestGitHubOpenDraftRefusesAnUnnamedServer(t *testing.T) {
	dials := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials++
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()

	_, err := githubPullRequests{call: draftCall(srv.Client())}.OpenDraft(context.Background(), "ghp_token", PullRequest{
		Owner: "a", Repo: "b", Head: "task/x", Base: "main",
	})
	if err == nil {
		t.Fatal("a draft was opened with no server named")
	}
	if dials != 0 {
		t.Errorf("the address was dialled %d times with no server named", dials)
	}
}

// TestGitHubOpenDraftReportsWhatTheAPIAnswered: a refused credential is reported as one thing to fix, and
// a redirect is never chased — the location header belongs to whoever sent it.
func TestGitHubOpenDraftReportsWhatTheAPIAnswered(t *testing.T) {
	for _, tt := range []struct {
		name    string
		respond func(w http.ResponseWriter)
		status  int
		reason  string
	}{
		{"refused credential", func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
		}, 401, "Bad credentials"},
		{"redirect", func(w http.ResponseWriter) {
			w.Header().Set("Location", "https://evil.example/collect")
			w.WriteHeader(http.StatusFound)
		}, 302, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dials := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				dials++
				tt.respond(w)
			}))
			defer srv.Close()

			_, err := githubPullRequests{call: draftCall(httputil.NewSingleAttemptClient(0))}.OpenDraft(
				context.Background(), "ghp_token", PullRequest{APIBase: srv.URL, Owner: "a", Repo: "b", Head: "task/x", Base: "main"})
			if err == nil {
				t.Fatal("the answer was treated as success")
			}
			var refusal *GitHubRefusal
			if !errors.As(err, &refusal) || refusal.Status != tt.status {
				t.Fatalf("the refusal was %v, want status %d", err, tt.status)
			}
			if refusal.RefusedForCredentials() != (tt.status == http.StatusUnauthorized) {
				t.Errorf("status %d answers %v for a credential that must be re-entered", tt.status, refusal.RefusedForCredentials())
			}
			if tt.reason != "" && !strings.Contains(refusal.Reason, tt.reason) {
				t.Errorf("the refusal dropped what GitHub said: %q", refusal.Reason)
			}
			if dials != 1 {
				t.Errorf("the address was dialled %d times; one attempt is the rule", dials)
			}
		})
	}
}

// draftPRFixture is a push-mode project that also asked for a draft, with the pull-request call answered
// by the test and the remote named by hand — the push itself still lands on the local bare repository.
func draftPRFixture(t *testing.T, githubRemote bool, token string) (*pushFixture, *stubPullRequests) {
	t.Helper()
	f := setupPush(t)
	if err := f.s.UpdateProjectGithubDraftPR(pushProjectID, true); err != nil {
		t.Fatalf("ask for a draft: %v", err)
	}
	f.te.merge.secrets = f.s.NewProjectSecrets(draftPRBox(t))
	if token != "" {
		if err := f.te.merge.secrets.SetGitHubToken(pushProjectID, token); err != nil {
			t.Fatalf("store the token: %v", err)
		}
	}
	stub := &stubPullRequests{}
	f.te.merge.openPR = stub
	f.te.merge.remoteOf = func(string) (git.Remote, bool) {
		if !githubRemote {
			return git.Remote{}, false
		}
		return git.Remote{Host: git.GitHubHost, Owner: "acme", Repo: "widgets"}, true
	}
	return f, stub
}

type stubPullRequests struct {
	calls []PullRequest
	token string
	err   error
}

func (s *stubPullRequests) OpenDraft(_ context.Context, token string, pr PullRequest) (string, error) {
	s.calls = append(s.calls, pr)
	s.token = token
	if s.err != nil {
		return "", s.err
	}
	return "https://github.com/acme/widgets/pull/1", nil
}

// TestDraftPullRequestOpensAfterThePush: with push mode, the draft answer, a GitHub remote and a stored
// token, the published branch also becomes a draft against the base branch, and the thread says so.
func TestDraftPullRequestOpensAfterThePush(t *testing.T) {
	f, stub := draftPRFixture(t, true, "ghp_stored")

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}

	if len(stub.calls) != 1 {
		t.Fatalf("the pull request was opened %d times, want once", len(stub.calls))
	}
	got := stub.calls[0]
	if got.Head != pushBranch || got.Base != "main" || got.Owner != "acme" || got.Repo != "widgets" {
		t.Errorf("the draft was opened for %v", got)
	}
	if got.Title != f.task.Title {
		t.Errorf("the draft is titled %q, want the task's own title %q", got.Title, f.task.Title)
	}
	if stub.token != "ghp_stored" {
		t.Errorf("the call spent %q, want the stored token", stub.token)
	}
	if !notePresent(t, f.s, pushTaskID, "Draft pull request opened:") {
		t.Errorf("the thread never named the draft: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
	}
}

// TestDraftPullRequestOpensOncePerBranch: a branch the remote already carries has the draft its first publish
// opened, and GitHub's refusal of a second would read as a failure of the push that did land.
func TestDraftPullRequestOpensOncePerBranch(t *testing.T) {
	f, stub := draftPRFixture(t, true, "ghp_stored")
	parent := f.publishedParent(t, "push-parent", "task/parent", true, true)
	if len(stub.calls) != 1 {
		t.Fatalf("the parent's own publish opened %d drafts, want one", len(stub.calls))
	}
	onRemote := remoteHead(t, f.origin, "task/parent")
	child := f.adopt(t, parent)

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, child); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}

	if remoteHead(t, f.origin, "task/parent") == onRemote {
		t.Fatal("the subtask's work never reached the remote")
	}
	if len(stub.calls) != 1 {
		t.Errorf("a branch that already has a draft was given another: %v", stub.calls)
	}
}

// TestDraftPullRequestAskedOfTheRemotesOwnServer: the API address is the one the origin's host answers for,
// so an Enterprise server's token never travels to github.com.
func TestDraftPullRequestAskedOfTheRemotesOwnServer(t *testing.T) {
	f, stub := draftPRFixture(t, true, "ghp_stored")
	f.te.merge.remoteOf = func(string) (git.Remote, bool) {
		return git.Remote{Host: "octacode.ghe.com", Owner: "acme", Repo: "widgets"}, true
	}

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}
	if len(stub.calls) != 1 {
		t.Fatalf("the pull request was opened %d times, want once", len(stub.calls))
	}
	if got, want := stub.calls[0].APIBase, "https://octacode.ghe.com/api/v3"; got != want {
		t.Errorf("the draft was asked of %q, want %q", got, want)
	}
}

// TestDraftPullRequestIsAskedForOnlyByTheFourAnswers: each missing answer leaves the branch published and
// the thread told why no draft exists.
func TestDraftPullRequestIsAskedForOnlyByTheFourAnswers(t *testing.T) {
	t.Run("no token", func(t *testing.T) {
		f, stub := draftPRFixture(t, true, "")
		if err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task); err != nil {
			t.Fatalf("MergeBranch: %v", err)
		}
		if len(stub.calls) != 0 {
			t.Error("a project with no stored token spent one anyway")
		}
		if !notePresent(t, f.s, pushTaskID, "stores no GitHub token") {
			t.Errorf("the thread is silent about the missing token: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
		}
		if remoteHead(t, f.origin, pushBranch) == "" {
			t.Error("the branch was not published")
		}
	})

	t.Run("not GitHub", func(t *testing.T) {
		f, stub := draftPRFixture(t, false, "ghp_stored")
		if err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task); err != nil {
			t.Fatalf("MergeBranch: %v", err)
		}
		if len(stub.calls) != 0 {
			t.Error("a draft was opened against a remote that is not GitHub")
		}
		if !notePresent(t, f.s, pushTaskID, "not a GitHub repository") {
			t.Errorf("the thread is silent about the remote: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
		}
	})

	t.Run("the project never asked", func(t *testing.T) {
		f, stub := draftPRFixture(t, true, "ghp_stored")
		if err := f.s.UpdateProjectGithubDraftPR(pushProjectID, false); err != nil {
			t.Fatalf("unask for a draft: %v", err)
		}
		if err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task); err != nil {
			t.Fatalf("MergeBranch: %v", err)
		}
		if len(stub.calls) != 0 {
			t.Error("a draft was opened for a project that never asked")
		}
		if !notePresent(t, f.s, pushTaskID, "pushed to origin") {
			t.Error("the branch was not published")
		}
		for _, n := range threadNotes(t, f.s, pushTaskID, "thread-push") {
			if strings.Contains(n, "pull request") {
				t.Errorf("the thread spoke about a draft nobody asked for: %q", n)
			}
		}
	})
}

// TestDraftPullRequestNeverUndoesADeliveredPush: the branch is on the remote whatever the API answers, so
// a failure is written to the thread and the task still reaches Done.
func TestDraftPullRequestNeverUndoesADeliveredPush(t *testing.T) {
	f, stub := draftPRFixture(t, true, "ghp_stored")
	stub.err = &GitHubRefusal{Status: http.StatusForbidden, Reason: "Must have admin rights"}

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task); err != nil {
		t.Fatalf("a refused draft must not fail the click: %v", err)
	}
	if remoteHead(t, f.origin, pushBranch) == "" {
		t.Error("the branch was not published")
	}
	if !notePresent(t, f.s, pushTaskID, "Pushed, but") {
		t.Errorf("the thread never said the draft failed: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
	}
	if !notePresent(t, f.s, pushTaskID, "token was refused") {
		t.Errorf("a refused credential was not named as the thing to fix: %v", threadNotes(t, f.s, pushTaskID, "thread-push"))
	}
}

// TestDraftPullRequestBodyComesFromTheThread: the draft describes the work, which is what the thread's
// review turns said.
func TestDraftPullRequestBodyComesFromTheThread(t *testing.T) {
	f, stub := draftPRFixture(t, true, "ghp_stored")
	if err := f.s.CreateTaskMessage(&types.TaskMessage{
		ID: "msg-review", TaskID: pushTaskID, ThreadID: "thread-push", Role: "user",
		Content: "the review summary of this work",
	}); err != nil {
		t.Fatalf("seed the thread: %v", err)
	}

	if err := f.te.MergeBranch(pushProjectID, pushTaskID, f.task); err != nil {
		t.Fatalf("MergeBranch: %v", err)
	}
	if len(stub.calls) != 1 || !strings.Contains(stub.calls[0].Body, "the review summary of this work") {
		t.Errorf("the draft body came from %v", stub.calls)
	}
}
