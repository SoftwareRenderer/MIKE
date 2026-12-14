package api

// The Review Changes panel's per-block revert, against a real repository: the run the request named goes
// and the runs around it stay, the index and the files on disk are both written, and a request the panel
// can no longer vouch for is refused without touching the tree (docs/git-operations.md → Revert one change
// block).

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/git"
	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

const (
	revertPath  = "tracked.txt"
	revertLines = "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\neleven\ntwelve\n"
	// Two edits seven lines apart, so git writes them as two hunks and the test can ask for one of them.
	revertEditA   = "two\n"
	revertEditATo = "TWO edited\n"
	revertEditB   = "nine\n"
	revertEditBTo = "NINE edited\n"
)

// revertFixture serves both revert routes over a repo holding one committed file of twelve lines.
func revertFixture(t *testing.T) (*GitHandler, *http.ServeMux, string) {
	t.Helper()
	h, s, _, _ := newTestGitHandler(t)
	repoPath := testgit.Repo(t)
	testgit.WriteFile(t, repoPath, revertPath, revertLines)
	testgit.Git(t, repoPath, "add", revertPath)
	testgit.Git(t, repoPath, "commit", "-m", "twelve lines")

	proj := &types.Project{ID: "revert-proj", Name: "revert-proj", Path: repoPath}
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/projects/{projectID}/git/revert-blocks", h.HandleProjectRevertBlocks)
	mux.HandleFunc("POST /api/projects/{projectID}/git/revert-blocks/undo", h.HandleProjectRevertBlocksUndo)
	return h, mux, repoPath
}

// editRevertFile applies the named substitutions to the committed file, as an editor would.
func editRevertFile(t *testing.T, repoPath string, edits ...[2]string) {
	t.Helper()
	content := revertLines
	for _, e := range edits {
		if !strings.Contains(content, e[0]) {
			t.Fatalf("the fixture does not hold %q", e[0])
		}
		content = strings.Replace(content, e[0], e[1], 1)
	}
	testgit.WriteFile(t, repoPath, revertPath, content)
}

// panelBlocks is what the panel names a change with: the spans the shared grammar gives the runs of the half
// it drew. Taking them from the grammar rather than writing them out makes these tests the round trip — the
// numbers a row carries are the numbers the write is matched on.
func panelBlocks(t *testing.T, repoPath string, cached bool) []git.DiffBlock {
	t.Helper()
	argv := []string{"-C", repoPath, "diff", "--no-ext-diff", "--no-textconv", "--no-color"}
	if cached {
		argv = append(argv, "--cached")
	}
	out, err := git.Command("", append(argv, "--", revertPath)...).Output()
	if err != nil {
		t.Fatalf("git diff: %v", err)
	}
	var blocks []git.DiffBlock
	for _, f := range git.ParseUnifiedDiff(string(out)) {
		for _, r := range f.Rows {
			if r.Block != nil {
				blocks = append(blocks, *r.Block)
			}
		}
	}
	return blocks
}

// postRevert is one click: one file, one half of its change, the runs it named.
func postRevert(t *testing.T, mux *http.ServeMux, path string, staged bool, blocks []git.DiffBlock) *httptest.ResponseRecorder {
	t.Helper()
	var body strings.Builder
	fmt.Fprintf(&body, `{"path":%q,"staged":%v,"blocks":[`, path, staged)
	for i, b := range blocks {
		if i > 0 {
			body.WriteString(",")
		}
		fmt.Fprintf(&body, `{"oldStart":%d,"oldLines":%d,"newStart":%d,"newLines":%d}`, b.OldStart, b.OldLines, b.NewStart, b.NewLines)
	}
	body.WriteString("]}")
	req := httptest.NewRequest("POST", "/api/projects/revert-proj/git/revert-blocks", strings.NewReader(body.String()))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// postRevertRaw sends a body the client would not have built, to reach the request's own refusals.
func postRevertRaw(t *testing.T, mux *http.ServeMux, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/projects/revert-proj/git/revert-blocks", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func revertAnswerOf(t *testing.T, rec *httptest.ResponseRecorder) revertAnswer {
	t.Helper()
	var got revertAnswer
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("answer is not the batch shape: %v — %s", err, rec.Body.String())
	}
	return got
}

func requireRevertRefused(t *testing.T, rec *httptest.ResponseRecorder, status int) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d: %s", rec.Code, status, rec.Body.String())
	}
	// A refusal is MIKE's sentence about what it refused; git's words stay in the log.
	if body := rec.Body.String(); body == "" || strings.Contains(body, "fatal:") {
		t.Errorf("a refusal must be MIKE's own sentence, not git's: %s", body)
	}
}

// TestRevertBlocksWritesOnlyTheRunItNamed is the whole reason the control exists: the change the reader
// pointed at goes back to HEAD and the changes they meant to keep stay put.
func TestRevertBlocksWritesOnlyTheRunItNamed(t *testing.T) {
	_, mux, repoPath := revertFixture(t)
	editRevertFile(t, repoPath,
		[2]string{revertEditA, revertEditATo},
		[2]string{revertEditB, revertEditBTo},
	)
	blocks := panelBlocks(t, repoPath, false)
	if len(blocks) != 2 {
		t.Fatalf("the fixture holds %d runs, want the two edits to be two hunks", len(blocks))
	}

	rec := postRevert(t, mux, revertPath, false, blocks[:1])
	if rec.Code != http.StatusOK {
		t.Fatalf("revert: %d %s", rec.Code, rec.Body.String())
	}
	answer := revertAnswerOf(t, rec)
	if len(answer.Applied) != 1 || answer.Applied[0] != revertPath {
		t.Errorf("applied = %v, want the one path", answer.Applied)
	}
	if answer.UndoToken == "" {
		t.Error("a revert that landed answered without a token to undo it with")
	}

	got := testgit.ReadFile(t, repoPath, revertPath)
	if strings.Contains(got, revertEditATo) {
		t.Errorf("the reverted run is still on disk:\n%s", got)
	}
	if !strings.Contains(got, "one\ntwo\nthree") {
		t.Errorf("HEAD's lines did not come back for the run that was named:\n%s", got)
	}
	if !strings.Contains(got, revertEditBTo) {
		t.Errorf("the run nobody named was written too:\n%s", got)
	}
	// The unstaged half is the only thing that moved: the index still holds HEAD.
	if out := testgit.GitOutput(t, repoPath, "diff", "--cached", "--", revertPath); out != "" {
		t.Errorf("the index was written by an unstaged revert: %q", out)
	}
}

// TestRevertBlocksStagedLeavesIndexAndDisk: a staged change lives in both places, and a revert that
// cleared only the index would show the same lines back as unstaged edits.
func TestRevertBlocksStagedLeavesIndexAndDisk(t *testing.T) {
	_, mux, repoPath := revertFixture(t)
	editRevertFile(t, repoPath,
		[2]string{revertEditA, revertEditATo},
		[2]string{revertEditB, revertEditBTo},
	)
	testgit.Git(t, repoPath, "add", revertPath)

	blocks := panelBlocks(t, repoPath, true)
	if len(blocks) != 2 {
		t.Fatalf("the staged half holds %d runs, want two", len(blocks))
	}
	rec := postRevert(t, mux, revertPath, true, blocks[1:])
	if rec.Code != http.StatusOK {
		t.Fatalf("revert: %d %s", rec.Code, rec.Body.String())
	}

	indexSide := testgit.GitOutput(t, repoPath, "diff", "--cached", "--", revertPath)
	diskSide := testgit.GitOutput(t, repoPath, "diff", "--", revertPath)
	if diskSide != "" {
		t.Errorf("the files on disk disagree with the index after a staged revert: %q", diskSide)
	}
	if !strings.Contains(indexSide, revertEditATo) || strings.Contains(indexSide, revertEditBTo) {
		t.Errorf("the index holds the wrong half:\n%s", indexSide)
	}
}

// TestRevertBlocksRefusesAStalePanel: the spans are the identity. A panel that has fallen behind git's
// answer costs a reload, never a write to the lines nearest the ones it remembered.
func TestRevertBlocksRefusesAStalePanel(t *testing.T) {
	_, mux, repoPath := revertFixture(t)
	editRevertFile(t, repoPath, [2]string{revertEditA, revertEditATo})
	blocks := panelBlocks(t, repoPath, false)
	if len(blocks) != 1 {
		t.Fatalf("the fixture holds %d runs, want one", len(blocks))
	}

	// The reader's click arrives after someone else edited the same run.
	testgit.WriteFile(t, repoPath, revertPath, strings.Replace(revertLines, "two\n", "two\ninserted\n", 1))
	before := testgit.ReadFile(t, repoPath, revertPath)

	rec := postRevert(t, mux, revertPath, false, blocks)
	requireRevertRefused(t, rec, http.StatusConflict)
	if got := testgit.ReadFile(t, repoPath, revertPath); got != before {
		t.Errorf("a refused revert wrote the file:\n%s", got)
	}
}

// TestRevertBlocksRefusesAChangeThatIsNotAnEdit: everything the control does not offer, and the answer it
// gives when it is asked for anyway.
func TestRevertBlocksRefusesAChangeThatIsNotAnEdit(t *testing.T) {
	for _, tt := range []struct {
		name   string
		plant  func(t *testing.T, repoPath string)
		staged bool
		status int
	}{
		{
			name: "an untracked file",
			plant: func(t *testing.T, repoPath string) {
				testgit.WriteFile(t, repoPath, "scratch.txt", "never committed\n")
			},
			status: http.StatusBadRequest,
		},
		{
			name:   "a file HEAD holds and the disk does not",
			plant:  func(t *testing.T, repoPath string) { testgit.Git(t, repoPath, "rm", "-q", revertPath) },
			status: http.StatusConflict,
		},
		{
			name:   "a created file",
			plant:  func(t *testing.T, repoPath string) { testgit.WriteFile(t, repoPath, "new.txt", "one\ntwo\n") },
			staged: true,
			status: http.StatusBadRequest,
		},
		{
			name: "the half the panel drew it in no longer holds it",
			plant: func(t *testing.T, repoPath string) {
				editRevertFile(t, repoPath, [2]string{revertEditA, revertEditATo})
			},
			staged: true,
			status: http.StatusConflict,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, mux, repoPath := revertFixture(t)
			tt.plant(t, repoPath)
			blocks := panelBlocks(t, repoPath, tt.staged)
			if len(blocks) == 0 {
				blocks = []git.DiffBlock{{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1}}
			}
			path := revertPath
			if tt.name == "an untracked file" {
				path = "scratch.txt"
			}
			if tt.name == "a created file" {
				testgit.Git(t, repoPath, "add", "new.txt")
				path = "new.txt"
			}
			rec := postRevert(t, mux, path, tt.staged, blocks)
			requireRevertRefused(t, rec, tt.status)
		})
	}
}

// TestRevertBlocksRefusesAPartlyStagedFile: the panel draws one half at a time, and a file whose index and
// disk halves both hold changes has two answers to "which lines", neither of them the one the click named.
func TestRevertBlocksRefusesAPartlyStagedFile(t *testing.T) {
	_, mux, repoPath := revertFixture(t)
	editRevertFile(t, repoPath, [2]string{revertEditA, revertEditATo})
	testgit.Git(t, repoPath, "add", revertPath)
	editRevertFile(t, repoPath, [2]string{revertEditB, revertEditBTo})
	before := testgit.ReadFile(t, repoPath, revertPath)

	rec := postRevert(t, mux, revertPath, false, panelBlocks(t, repoPath, false))
	requireRevertRefused(t, rec, http.StatusConflict)
	if got := testgit.ReadFile(t, repoPath, revertPath); got != before {
		t.Errorf("a refused revert wrote the file:\n%s", got)
	}
}

// TestRevertBlocksRefusesTheRequestRatherThanGuessing: the body's own refusals, each naming what it
// refused, and none of them reaching git.
func TestRevertBlocksRefusesTheRequestRatherThanGuessing(t *testing.T) {
	_, mux, repoPath := revertFixture(t)
	editRevertFile(t, repoPath, [2]string{revertEditA, revertEditATo})
	before := testgit.ReadFile(t, repoPath, revertPath)

	for _, tt := range []struct {
		name string
		body string
	}{
		{"no path", `{"staged":false,"blocks":[{"oldStart":1,"oldLines":1,"newStart":1,"newLines":1}]}`},
		{"no blocks", `{"path":"tracked.txt","staged":false,"blocks":[]}`},
		{"a block with nothing on either side", `{"path":"tracked.txt","staged":false,"blocks":[{"oldStart":1,"oldLines":0,"newStart":1,"newLines":0}]}`},
		{"a negative count", `{"path":"tracked.txt","staged":false,"blocks":[{"oldStart":1,"oldLines":-1,"newStart":1,"newLines":1}]}`},
		{"a path outside the repository", `{"path":"../escape.txt","staged":false,"blocks":[{"oldStart":1,"oldLines":1,"newStart":1,"newLines":1}]}`},
		{"an absolute path", `{"path":"/etc/passwd","staged":false,"blocks":[{"oldStart":1,"oldLines":1,"newStart":1,"newLines":1}]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rec := postRevertRaw(t, mux, tt.body)
			requireRevertRefused(t, rec, http.StatusBadRequest)
			if got := testgit.ReadFile(t, repoPath, revertPath); got != before {
				t.Errorf("a refused request wrote the file:\n%s", got)
			}
		})
	}
}

// TestRevertBlocksRefusesAPathReachingOutOfTheRepository: the write follows the path the request names, so
// it is jailed lexically and by what it resolves to — including a tracked link whose target is outside the
// checkout (docs/confinement.md → File endpoints).
func TestRevertBlocksRefusesAPathReachingOutOfTheRepository(t *testing.T) {
	_, mux, repoPath := revertFixture(t)
	outside := filepath.Join(t.TempDir(), "elsewhere.txt")
	if err := os.WriteFile(outside, []byte(revertLines), 0o644); err != nil {
		t.Fatalf("write outside: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(repoPath, "link.txt")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	testgit.Git(t, repoPath, "add", "link.txt")
	testgit.Git(t, repoPath, "commit", "-m", "a link out")

	rec := postRevert(t, mux, "link.txt", false, []git.DiffBlock{{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1}})
	requireRevertRefused(t, rec, http.StatusBadRequest)
	got, err := os.ReadFile(outside)
	if err != nil || string(got) != revertLines {
		t.Errorf("the write reached through the link and touched the target: %q %v", got, err)
	}
}

// TestRevertBlocksAnswersInTheBatchShape: the panel reports a git write by what it says moved, so a revert
// that wrote nothing cannot answer as though it had.
func TestRevertBlocksAnswersInTheBatchShape(t *testing.T) {
	_, mux, repoPath := revertFixture(t)
	editRevertFile(t, repoPath, [2]string{revertEditA, revertEditATo})
	rec := postRevert(t, mux, revertPath, false, panelBlocks(t, repoPath, false))
	answer := revertAnswerOf(t, rec)
	if answer.Status != "ok" || answer.Action != "reverted" {
		t.Errorf("answer = %+v, want status ok and action reverted", answer)
	}
	if answer.Failed == nil || len(answer.Failed) != 0 {
		t.Errorf("failed = %v, want an empty list rather than null", answer.Failed)
	}
	if answer.Applied == nil {
		t.Error("applied must be a list, even when one path moved")
	}
}
