package exec

// One Utility request answers for the task's two names, so these tests hold the two halves apart: a title
// that came and a branch name that did not leaves the title landed and the branch on its ID, and a call
// that never answered leaves both on the names the task was given at creation.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"mike/backend/types"
)

func TestParseTaskNames(t *testing.T) {
	for answer, want := range map[string][2]string{
		"Fix the login bug\nfix login bug":                            {"Fix the login bug", "fix-login-bug"},
		"Label # Fix the login bug\nfix login bug":                    {"Fix the login bug", "fix-login-bug"},
		"Label #1: Fix the login bug\nLabel #2: fix login bug":        {"Fix the login bug", "fix-login-bug"},
		"Title: Fix the login bug\nBranch: fix login bug":             {"Fix the login bug", "fix-login-bug"},
		"Fix the login bug\nLabel # fix login bug":                    {"Fix the login bug", "fix-login-bug"},
		"label # Fix the login bug\nbranch: fix login bug":            {"Fix the login bug", "fix-login-bug"},
		"Fix the login bug":                                           {"Fix the login bug", ""},              // no second line: no name asked for
		"fix-login-bug":                                               {"", "fix-login-bug"},                  // a lone slug names the branch, not the title
		"Fix the login bug\n\nfix login bug":                          {"Fix the login bug", "fix-login-bug"}, // the blank line between them is spacing
		"Fix the login bug\nfix login bug now please today right now": {`Fix the login bug`, ``},              // over the limit, refused rather than cut
		"Fix the login bug\nBranch: fix login bug now please today right now": {
			"Fix the login bug", "",
		},
		"Fix the login bug on the settings page for the billing area\nfix login": {
			"", "fix-login", // an overlength title falls back without costing the branch name
		},
		"Title: Fix the login bug on the settings page for the billing area\nBranch: fix login": {
			"", "fix-login", // prefix removal happens before the title limit is judged
		},
		"fix-login-bug\nfix login bug":         {"", "fix-login-bug"}, // a kebab-case title falls back without costing the branch name
		"Fix the login bug\n\"Fix Login Bug\"": {"Fix the login bug", "fix-login-bug"},
		"Fix the login bug\n###":               {"Fix the login bug", ""},
		"":                                     {"", ""},
		"\n":                                   {"", ""},
	} {
		title, slug := parseTaskNames(answer)
		if title != want[0] || slug != want[1] {
			t.Errorf("parseTaskNames(%q) = (%q, %q), want (%q, %q)", answer, title, slug, want[0], want[1])
		}
	}
}

func TestParseTaskNamesEnforcesTitleCharacterLimit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		title     string
		wantTitle string
	}{
		{name: "fifty characters", title: strings.Repeat("構", 50), wantTitle: strings.Repeat("構", 50)},
		{name: "fifty-one characters", title: strings.Repeat("構", 51), wantTitle: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title, branch := parseTaskNames(tc.title + "\nfix-login")
			if title != tc.wantTitle {
				t.Errorf("title = %q, want %q", title, tc.wantTitle)
			}
			if branch != "fix-login" {
				t.Errorf("branch = %q, want fix-login", branch)
			}
		})
	}
}

// namingLLM answers the naming request with what the model said, and counts the requests it saw.
type namingLLM struct {
	server *httptest.Server
	calls  int
	body   string
}

func newNamingLLM(answer string) *namingLLM {
	m := &namingLLM{}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.calls++
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		m.body = string(buf[:n])
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":` +
			quoteJSON(answer) + `,"finish_reason":"stop"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	return m
}

// quoteJSON is the JSON string literal for a model's answer, newlines and all.
func quoteJSON(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// namingTask is a task created the way the board creates one: a first-line title, a branch named by its
// ID, and the prompt the naming call reads.
func namingTask(t *testing.T, te *TaskExecutor, projectID, taskID, url string, spinner bool) {
	t.Helper()
	task := &types.Task{
		ID: taskID, ProjectID: projectID, Title: autoTitleOf("Fix the login bug, please"),
		Prompt: "Fix the login bug, please", Status: types.StatusReview,
		Branch: "task/" + taskID, TitleGenerating: spinner,
		LlamaServerURL: url, ModelName: "m1",
	}
	if err := te.store.CreateTask(task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if _, _, made, err := te.worktreeMgr.CreateTaskWorktree(projectID, taskID, task.Branch, ""); err != nil {
		t.Fatalf("create the worktree: %v", err)
	} else if made != task.Branch {
		t.Fatalf("the task got branch %q, want %q", made, task.Branch)
	}
}

func autoTitleOf(prompt string) string {
	return types.ClipMark(types.FirstLine(prompt), 77, "...")
}

func TestNameTask(t *testing.T) {
	t.Parallel()

	t.Run("both halves land, and the branch takes the name", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		const taskID = "task-name-both"
		m := newNamingLLM("Fix the login bug\nfix login bug")
		defer m.server.Close()
		namingTask(t, te, projectID, taskID, m.server.URL, true)

		te.nameTask(context.Background(), projectID, taskID)

		task, err := te.store.Task(projectID, taskID)
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		if task.Title != "Fix the login bug" {
			t.Errorf("title = %q, want the model's line", task.Title)
		}
		if task.BranchName != "fix-login-bug" {
			t.Errorf("branch_name = %q, want the model's words", task.BranchName)
		}
		if task.Branch != "task/fix-login-bug" {
			t.Errorf("branch = %q; the answer arrived, so this was a safe point to rename at", task.Branch)
		}
		if task.TitleGenerating {
			t.Error("title_generating stayed set after the answer")
		}
		if m.calls != 1 {
			t.Errorf("the naming request ran %d times, want 1", m.calls)
		}
		// The word limit in the sentence is the constant the judge uses, so the two cannot disagree.
		if !strings.Contains(m.body, strconv.Itoa(types.BranchNameMaxWords)) {
			t.Errorf("the prompt never named the limit the answer is judged by: %s", m.body)
		}
		rows, err := te.store.TaskMessages(taskID, "")
		if err != nil {
			t.Fatalf("read messages: %v", err)
		}
		if !hasRole(rows, "title") {
			t.Error("the call's cost went unrecorded; project stats count the title role")
		}
	})

	t.Run("a name over the word limit is refused and the title still lands", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		const taskID = "task-name-too-long"
		m := newNamingLLM("Fix the login bug\nfix the login bug right now please")
		defer m.server.Close()
		namingTask(t, te, projectID, taskID, m.server.URL, true)

		te.nameTask(context.Background(), projectID, taskID)

		task, err := te.store.Task(projectID, taskID)
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		if task.Title != "Fix the login bug" {
			t.Errorf("title = %q; a refused name must not cost the task its title", task.Title)
		}
		if task.BranchName != "" {
			t.Errorf("branch_name = %q; an over-long answer is refused, not cut", task.BranchName)
		}
		if task.Branch != "task/"+taskID {
			t.Errorf("branch = %q, want the name it was given at creation", task.Branch)
		}
	})

	t.Run("a title that came with no name under it keeps the first line as its own title", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		const taskID = "task-name-one-line"
		m := newNamingLLM("fix login bug")
		defer m.server.Close()
		namingTask(t, te, projectID, taskID, m.server.URL, true)

		te.nameTask(context.Background(), projectID, taskID)

		task, err := te.store.Task(projectID, taskID)
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		// One line is the title, because the prompt asks for the title first. Nothing is guessed as a
		// name from a line that may be a title the model wrote instead.
		if task.Title != "fix login bug" {
			t.Errorf("title = %q, want the model's line", task.Title)
		}
		if task.BranchName != "" {
			t.Errorf("branch_name = %q; the first line is not the branch's line", task.BranchName)
		}
	})

	t.Run("a lone kebab-case name does not replace the title", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		const taskID = "task-name-kebab-only"
		m := newNamingLLM("fix-login-bug")
		defer m.server.Close()
		namingTask(t, te, projectID, taskID, m.server.URL, true)

		te.nameTask(context.Background(), projectID, taskID)

		task, err := te.store.Task(projectID, taskID)
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		if task.Title != "Fix the login bug, please" {
			t.Errorf("title = %q, want the prompt-derived title", task.Title)
		}
		if task.BranchName != "fix-login-bug" {
			t.Errorf("branch_name = %q, want fix-login-bug", task.BranchName)
		}
	})

	t.Run("an overlong model title does not replace the title", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		const taskID = "task-name-overlong-title"
		m := newNamingLLM(strings.Repeat("x", 51) + "\nfix-login-bug")
		defer m.server.Close()
		namingTask(t, te, projectID, taskID, m.server.URL, true)

		te.nameTask(context.Background(), projectID, taskID)

		task, err := te.store.Task(projectID, taskID)
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		if task.Title != "Fix the login bug, please" {
			t.Errorf("title = %q, want the prompt-derived title", task.Title)
		}
		if task.BranchName != "fix-login-bug" {
			t.Errorf("branch_name = %q, want the valid branch name", task.BranchName)
		}
	})

	t.Run("a task that asked for no title keeps its own", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		const taskID = "task-name-short-prompt"
		m := newNamingLLM("A better title\nfix login bug")
		defer m.server.Close()
		// isShortTitle gates the spinner: the person's own first line is the title, and the call is
		// asking only for the branch name.
		namingTask(t, te, projectID, taskID, m.server.URL, false)

		te.nameTask(context.Background(), projectID, taskID)

		task, err := te.store.Task(projectID, taskID)
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		if task.Title != "Fix the login bug, please" {
			t.Errorf("title = %q; a task that never asked for a title keeps the line it was given", task.Title)
		}
		if task.BranchName != "fix-login-bug" {
			t.Errorf("branch_name = %q, want the name the task asked for", task.BranchName)
		}
	})

	t.Run("a call that fails leaves both names as they were", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		const taskID = "task-name-call-failed"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"provider is down"}}`))
		}))
		defer srv.Close()
		namingTask(t, te, projectID, taskID, srv.URL, true)

		te.nameTask(context.Background(), projectID, taskID)

		task, err := te.store.Task(projectID, taskID)
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		if task.Title != "Fix the login bug, please" || task.BranchName != "" {
			t.Errorf("a failed call changed a name: title=%q branch_name=%q", task.Title, task.BranchName)
		}
		if task.Branch != "task/"+taskID {
			t.Errorf("branch = %q, want the name it was given at creation", task.Branch)
		}
		if task.TitleGenerating {
			t.Error("title_generating stayed set after a failed call; the board would wait forever")
		}
	})

	t.Run("a name whose rename is refused waits for the next safe point", func(t *testing.T) {
		te, _, projectID, _ := setupExecutorWithGit(t)
		const taskID = "task-name-held"
		m := newNamingLLM("Fix the login bug\nfix login bug")
		defer m.server.Close()
		namingTask(t, te, projectID, taskID, m.server.URL, true)

		release, held := te.TryLockWorktree(taskID)
		if !held {
			t.Fatal("fixture: the worktree lock should be free")
		}
		te.nameTask(context.Background(), projectID, taskID)
		release()

		task, err := te.store.Task(projectID, taskID)
		if err != nil {
			t.Fatalf("get task: %v", err)
		}
		if task.BranchName != "fix-login-bug" {
			t.Fatalf("branch_name = %q; the chosen name is kept whatever the rename did", task.BranchName)
		}
		if task.Branch != "task/"+taskID {
			t.Errorf("branch = %q; the branch was renamed while a turn held the worktree", task.Branch)
		}
	})
}

func TestNameTaskAsyncStopsWithDetachedParent(t *testing.T) {
	te, _, projectID, _ := setupExecutorWithGit(t)
	parent, cancelParent := context.WithCancel(t.Context())
	defer cancelParent()
	te.detached = func() (context.Context, context.CancelFunc) {
		return context.WithCancel(parent)
	}

	started := make(chan struct{}, 1)
	done := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseProvider := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseProvider()
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		select {
		case done <- struct{}{}:
		default:
		}
	}))
	defer func() {
		releaseProvider()
		server.CloseClientConnections()
		server.Close()
	}()

	const taskID = "task-naming-detached"
	namingTask(t, te, projectID, taskID, server.URL, true)
	te.NameTaskAsync(projectID, taskID)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("naming request did not start")
	}
	cancelParent()
	deadline := time.Now().Add(2 * time.Second)
	for {
		task, err := te.store.Task(projectID, taskID)
		if err != nil {
			t.Fatalf("get task after cancellation: %v", err)
		}
		if !task.TitleGenerating {
			releaseProvider()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("provider handler did not stop during test cleanup")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("naming did not finish after its provider request was cancelled")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func hasRole(rows []types.TaskMessage, role string) bool {
	for i := range rows {
		if rows[i].Role == role {
			return true
		}
	}
	return false
}
