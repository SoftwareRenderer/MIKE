package exec

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"mike/backend/httputil"
	"mike/backend/types"
	"mike/pkg/logging"
	"mike/pkg/subproc"
)

// githubAPIVersion pins the REST revision this call is written against; draftPRTimeout bounds it. The call
// never fails a click: the push already landed.
const (
	githubAPIVersion = "2022-11-28"
	draftPRTimeout   = 20 * time.Second
)

// pullRequestBodyMax caps the part MIKE writes into the draft's body. The title and the branch names are
// GitHub's to truncate.
const pullRequestBodyMax = 4000

// PullRequest is the draft to open for a published branch.
type PullRequest struct {
	// APIBase is where the repository's GitHub server serves its REST API, from git.Remote.APIBase. The
	// opener never picks one: an empty base refuses the call rather than sending a token anywhere.
	APIBase string
	Owner   string
	Repo    string
	Title   string
	Body    string
	Head    string
	Base    string
}

// PullRequestOpener opens one draft pull request. The executor holds an opener rather than an HTTP call so
// a test answers without a network; production gets githubPullRequests.
type PullRequestOpener interface {
	OpenDraft(ctx context.Context, token string, pr PullRequest) (url string, err error)
}

// GitHubRefusal is what the API said back: its status and the one sentence it wrote. A refused credential
// and a missing branch need different words, so the caller decides them.
type GitHubRefusal struct {
	Status int
	Reason string
}

func (e *GitHubRefusal) Error() string {
	return fmt.Sprintf("github answered %d: %s", e.Status, e.Reason)
}

// RefusedForCredentials reports the two statuses that mean the stored token is the thing to fix.
func (e *GitHubRefusal) RefusedForCredentials() bool {
	return httputil.RefusedForCredentials(e.Status)
}

// outboundCall is the one HTTP call a draft costs. A test supplies its own, because the egress client
// refuses the loopback address a test serves from.
type outboundCall func(ctx context.Context, r httputil.OutboundRequest) (*httputil.OutboundAnswer, error)

// githubPullRequests is the production opener: one attempt, redirects refused, a public address only, all
// of which httputil's egress client is what enforces.
type githubPullRequests struct {
	call outboundCall
}

func (g githubPullRequests) OpenDraft(ctx context.Context, token string, pr PullRequest) (string, error) {
	if pr.APIBase == "" {
		return "", errors.New("the repository's GitHub server is not named")
	}
	payload, err := json.Marshal(map[string]any{
		"title": pr.Title,
		"head":  pr.Head,
		"base":  pr.Base,
		"body":  pr.Body,
		"draft": true,
	})
	if err != nil {
		return "", err
	}
	call := g.call
	if call == nil {
		call = httputil.DoOutbound
	}
	answer, err := call(ctx, httputil.OutboundRequest{
		Method:  "POST",
		URL:     pr.APIBase + "/repos/" + pr.Owner + "/" + pr.Repo + "/pulls",
		Timeout: draftPRTimeout,
		Headers: map[string]string{
			"Authorization":        "Bearer " + token,
			"X-GitHub-Api-Version": githubAPIVersion,
		},
		Body: bytes.NewReader(payload),
	})
	if err != nil {
		return "", err
	}
	if !answer.OK() {
		return "", githubRefusal(answer)
	}
	var opened struct {
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(answer.Body, &opened); err != nil {
		return "", fmt.Errorf("the draft pull request answer was not readable")
	}
	return opened.HTMLURL, nil
}

// githubRefusal keeps GitHub's own sentence, bounded: a 404 for a repository the token cannot see and a 422
// for a branch that never arrived both come with the one line that says what to fix.
func githubRefusal(answer *httputil.OutboundAnswer) error {
	var body struct {
		Message string `json:"message"`
	}
	// A body that is not JSON leaves Reason empty, which is the honest answer: the server said nothing
	// readable, and the status is what the caller decides from.
	_ = json.Unmarshal(answer.Body, &body)
	return &GitHubRefusal{
		Status: answer.StatusCode,
		Reason: strings.TrimSpace(subproc.Summarize([]byte(body.Message), 200)),
	}
}

// draftPullRequest opens the draft a push-mode project asked for, once its branch is on the remote. It never
// fails the push: the branch is published whatever this answers, and the person can open the pull request
// themselves. A server with no opener, a project with no token, and a remote that is not GitHub each open
// nothing and say so — every outcome is written to the thread, because a silent absence of a draft reads as
// one that exists.
func (m *mergeOrchestrator) draftPullRequest(projectID string, task *types.Task, project *types.Project, head, base string) {
	if !project.GithubDraftPR {
		return
	}
	note := func(severity, content string) {
		m.logSystemMessage(task.ID, task.CurrentThreadID, severity, content)
	}

	// Where the origin names no GitHub server there is no API address to spend a token on, and that is the
	// refusal the thread reports.
	remote, _ := m.remoteOf(project.Path)
	apiBase, isGitHub := remote.APIBase()
	if !isGitHub {
		note("warning", "No draft pull request: this project's origin is not a GitHub repository.")
		return
	}
	if m.secrets == nil || m.openPR == nil {
		note("warning", "No draft pull request: this server opens none.")
		return
	}
	token, ok := m.secrets.GitHubToken(projectID)
	if !ok {
		note("warning", "No draft pull request: this project stores no GitHub token (Settings → the project's tab).")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), draftPRTimeout)
	defer cancel()
	opened, err := m.openPR.OpenDraft(ctx, token, PullRequest{
		APIBase: apiBase,
		Owner:   remote.Owner,
		Repo:    remote.Repo,
		Title:   m.pullRequestTitle(task),
		Body:    m.pullRequestBody(task),
		Head:    head,
		Base:    base,
	})
	if err != nil {
		logging.For(logging.Merge).With(logging.TaskID, task.ID).Warnf("draft pull request for %s failed: %v", head, err)
		var refusal *GitHubRefusal
		if errors.As(err, &refusal) && refusal.RefusedForCredentials() {
			note("error", "Pushed, but the stored GitHub token was refused — the draft pull request was not opened.")
			return
		}
		note("error", fmt.Sprintf("Pushed, but no draft pull request was opened: %s", subproc.Summarize([]byte(err.Error()), 200)))
		return
	}
	note("info", fmt.Sprintf("Draft pull request opened: %s", opened))
}

// pullRequestTitle is what the person typed for this work; a task with no title publishes its branch name.
func (m *mergeOrchestrator) pullRequestTitle(task *types.Task) string {
	if title := strings.TrimSpace(task.Title); title != "" {
		return title
	}
	return task.Branch
}

// pullRequestBody is what the thread said since the last commit — the same window the commit message is
// written from, so the draft describes the work the branch carries.
func (m *mergeOrchestrator) pullRequestBody(task *types.Task) string {
	body := strings.TrimSpace(m.commitWindow(task).text())
	if body == "" {
		return strings.TrimSpace(task.Prompt)
	}
	if len(body) > pullRequestBodyMax {
		// Cut on a rune boundary: half a rune arrives in the draft as junk.
		cut := pullRequestBodyMax
		for cut > 0 && !utf8.RuneStart(body[cut]) {
			cut--
		}
		body = body[:cut]
	}
	return body
}
