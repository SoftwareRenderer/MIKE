package exec

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"mike/backend/types"

	"mike/pkg/bridge"
	"mike/pkg/bridge/protocol"
	"mike/pkg/textedit"
)

// TestExecuteTool_EditFile covers applyEditReplacements, which answers from positions found in the original
// content, so every shape it refuses is one the model can correct. The refusal is the whole answer: nothing
// is written.
func TestExecuteTool_EditFile(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		absent  bool // the file does not exist at all
		edits   string
		want    string // the file's content after a successful edit
		wantErr string // the substring the refusal must carry
	}{
		{
			name: "single edit", content: "hello world\nfoo bar\nbaz qux",
			edits: `[{"oldText":"hello world","newText":"goodbye world"}]`,
			want:  "goodbye world\nfoo bar\nbaz qux",
		},
		{
			name: "multiple edits in one pass", content: "alpha\nbeta\ngamma\ndelta",
			edits: `[{"oldText":"alpha","newText":"ALPHA"},{"oldText":"gamma","newText":"GAMMA"}]`,
			want:  "ALPHA\nbeta\nGAMMA\ndelta",
		},
		{
			name: "oldText not found", content: "hello world",
			edits: `[{"oldText":"not here","newText":"replacement"}]`, wantErr: "not found",
		},
		{
			name: "oldText appears more than once", content: "foo\nbar\nfoo\nbaz",
			edits: `[{"oldText":"foo","newText":"BAR"}]`, wantErr: "multiple times",
		},
		{
			name: "overlapping edits", content: "abcdefgh",
			edits: `[{"oldText":"abcd","newText":"ABCD"},{"oldText":"cdef","newText":"CDEF"}]`, wantErr: "overlap",
		},
		{
			name: "empty oldText", content: "content",
			edits: `[{"oldText":"","newText":"replacement"}]`, wantErr: "empty",
		},
		{
			name: "no edits", content: "content",
			edits: `[]`, wantErr: "no edits",
		},
		{
			name: "missing file", absent: true,
			edits: `[{"oldText":"x","newText":"y"}]`, wantErr: "Error:",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if !tc.absent {
				if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte(tc.content), 0o644); err != nil {
					t.Fatalf("seed file: %v", err)
				}
			}
			te := newBareTestExecutor(t)

			result, ok := te.executeTool(t.Context(), "edit_file", map[string]any{
				"path":  "test.txt",
				"edits": jsontext.Value(tc.edits),
			}, dir, &types.Task{}, &executionState{}, nil)

			if tc.wantErr != "" {
				if ok {
					t.Fatalf("expected failure, got success: %s", result)
				}
				if !strings.Contains(result, tc.wantErr) {
					t.Errorf("refusal %q does not say %q", result, tc.wantErr)
				}
				got, err := os.ReadFile(filepath.Join(dir, "test.txt"))
				if tc.absent {
					if err == nil {
						t.Errorf("a refused edit created the file: %q", got)
					}
					return
				}
				if err != nil {
					t.Fatalf("read file after refusal: %v", err)
				}
				if string(got) != tc.content {
					t.Errorf("the refused edit changed the file to %q", got)
				}
				return
			}

			if !ok {
				t.Fatalf("expected success, got failure: %s", result)
			}
			data, err := os.ReadFile(filepath.Join(dir, "test.txt"))
			if err != nil {
				t.Fatalf("read file: %v", err)
			}
			if string(data) != tc.want {
				t.Errorf("got %q, want %q", string(data), tc.want)
			}
		})
	}
}

// sandboxEditRecorder is a test edit callback that records the edits/path it receives and optionally fails
// the first call with a bridge error. When it runs without error it applies the edits to the file on disk,
// mirroring the sandbox agent's behavior.
type sandboxEditRecorder struct {
	mu     sync.Mutex
	path   string
	calls  []protocol.Edit
	failN  int // fail the Nth call (1-based); 0 = never fail
	callsN int
}

func (r *sandboxEditRecorder) callback(dir string) editFunc {
	return func(_ context.Context, path string, edits []protocol.Edit) error {
		r.mu.Lock()
		r.callsN++
		r.path = path
		r.calls = append(r.calls, edits...)
		fail := r.failN > 0 && r.callsN == r.failN
		r.mu.Unlock()
		if fail {
			return bridge.ErrBrokenPipe
		}
		data, err := os.ReadFile(filepath.Join(dir, path))
		if err != nil {
			return err
		}
		content := string(data)
		for i, e := range edits {
			idx := strings.Index(content, e.OldText)
			if idx == -1 {
				return fmt.Errorf("edits[%d].oldText not found in file", i)
			}
			content = content[:idx] + e.NewText + content[idx+len(e.OldText):]
		}
		return os.WriteFile(filepath.Join(dir, path), []byte(content), 0644)
	}
}

func TestExecuteTool_EditFile_SandboxDelegation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	content := "alpha\nbeta\ngamma\ndelta"
	testFile := filepath.Join(dir, "test.txt")
	if err := os.WriteFile(testFile, []byte(content), 0644); err != nil {
		t.Fatalf("write test file: %v", err)
	}

	rec := &sandboxEditRecorder{}
	state := &executionState{
		projectName:  "test",
		sandboxRead:  nil, // must NOT be used when sandboxEdit is present
		sandboxWrite: nil, // must NOT be used when sandboxEdit is present
		sandboxEdit:  rec.callback(dir),
	}

	te := newBareTestExecutor(t)
	editsJSON, _ := json.Marshal([]map[string]any{
		{"oldText": "alpha", "newText": "ALPHA"},
		{"oldText": "gamma", "newText": "GAMMA"},
	})
	result, ok := te.executeTool(t.Context(), "edit_file", map[string]any{
		"path":  "test.txt",
		"edits": jsontext.Value(editsJSON),
	}, dir, &types.Task{}, state, nil)
	if !ok {
		t.Fatalf("expected success, got failure: %s", result)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.path != "test.txt" {
		t.Errorf("sandboxEdit got path %q, want %q", rec.path, "test.txt")
	}
	if len(rec.calls) != 2 {
		t.Fatalf("sandboxEdit got %d edits, want 2", len(rec.calls))
	}
	if rec.calls[0] != (protocol.Edit{OldText: "alpha", NewText: "ALPHA"}) ||
		rec.calls[1] != (protocol.Edit{OldText: "gamma", NewText: "GAMMA"}) {
		t.Errorf("sandboxEdit got edits %+v", rec.calls)
	}

	if !strings.Contains(result, "Edited test.txt (2 edit(s) applied)") {
		t.Errorf("unexpected result: %q", result)
	}

	data, err := os.ReadFile(testFile)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if want := "ALPHA\nbeta\nGAMMA\ndelta"; string(data) != want {
		t.Errorf("got %q, want %q", string(data), want)
	}
}

// TestExecuteTool_CallbackFailureIsTheAnswer hands the model the callback's own sentence, so the
// container's reason for refusing (or the host's) is never replaced by a generic failure.
func TestExecuteTool_CallbackFailureIsTheAnswer(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		tool    string
		args    func(dir string) map[string]any
		state   func(t *testing.T, dir string) *executionState
		wantSub string
	}{
		{
			name: "sandbox write", tool: "write_file",
			args: func(string) map[string]any {
				return map[string]any{"path": "readonly.txt", "content": "data"}
			},
			state: func(*testing.T, string) *executionState {
				return &executionState{sandboxWrite: func(_ context.Context, path, content string) (int64, error) {
					return 0, fmt.Errorf("permission denied")
				}}
			},
			wantSub: "Error: permission denied",
		},
		{
			name: "sandbox edit", tool: "edit_file",
			args: func(string) map[string]any {
				return map[string]any{"path": "test.txt", "edits": jsontext.Value(`[{"oldText":"nope","newText":"x"}]`)}
			},
			state: func(t *testing.T, dir string) *executionState {
				if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte("hello world"), 0o644); err != nil {
					t.Fatalf("seed file: %v", err)
				}
				return &executionState{
					projectName: "test",
					sandboxEdit: func(_ context.Context, path string, edits []protocol.Edit) error {
						// The bridge's answer is textedit's sentence, not one retyped here.
						_, err := textedit.Apply("hello world", []textedit.Edit{{OldText: "nope", NewText: "x"}})
						return err
					},
				}
			},
			wantSub: "not found in file",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			te := newBareTestExecutor(t)
			result, ok := te.executeTool(t.Context(), tc.tool, tc.args(dir), dir, &types.Task{}, tc.state(t, dir), nil)
			if ok {
				t.Fatalf("expected failure, got success: %s", result)
			}
			if !strings.Contains(result, tc.wantSub) {
				t.Errorf("result %q does not carry the cause %q", result, tc.wantSub)
			}
		})
	}
}

// BenchmarkExecuteTool_EditFile measures the cost of applying many edits to a large file. The apply path
// is O(file size) regardless of edit count; a per-edit full-string rebuild would show up here as a
// dramatic per-op time increase.
func BenchmarkExecuteTool_EditFile(b *testing.B) {
	const nEdits = 2000
	var content strings.Builder
	for i := range nEdits {
		content.WriteString(fmt.Sprintf("some code line %d with content to pad the file\n", i))
		content.WriteString(fmt.Sprintf("MARKER_%04d\n", i))
	}
	fileContent := content.String()
	// Fixed-width markers keep every marker from being a substring of another, so each
	// oldText is unique and the edit succeeds.
	edits := make([]map[string]any, nEdits)
	for j := range nEdits {
		edits[j] = map[string]any{
			"oldText": fmt.Sprintf("MARKER_%04d", j),
			"newText": fmt.Sprintf("REPLACED_%04d", j),
		}
	}
	editsJSON, _ := json.Marshal(edits)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dir := b.TempDir()
		path := filepath.Join(dir, "test.txt")
		if err := os.WriteFile(path, []byte(fileContent), 0644); err != nil {
			b.Fatal(err)
		}
		te := newBareTestExecutor(b)
		result, ok := te.executeTool(b.Context(), "edit_file", map[string]any{
			"path":  "test.txt",
			"edits": jsontext.Value(editsJSON),
		}, dir, &types.Task{}, &executionState{}, nil)
		if !ok {
			b.Fatalf("edit_file failed: %s", result)
		}
	}
}

func TestExecuteTool_EditFile_OutsideWorktreeIsAHostEdit(t *testing.T) {
	t.Parallel()
	// edit_file reads and writes the same path, so on a host task it edits whatever
	// ".." names — one rule for both halves, never a middle ground where the read
	// escapes and the write does not.
	base := t.TempDir()
	worktree := filepath.Join(base, "worktree")
	if err := os.Mkdir(worktree, 0o755); err != nil {
		t.Fatalf("create worktree dir: %v", err)
	}
	target := filepath.Join(base, "victim.txt")
	if err := os.WriteFile(target, []byte("x"), 0o644); err != nil {
		t.Fatalf("seed file outside the worktree: %v", err)
	}

	te := newBareTestExecutor(t)
	editsJSON, _ := json.Marshal([]map[string]any{
		{"oldText": "x", "newText": "y"},
	})

	result, ok := te.executeTool(t.Context(), "edit_file", map[string]any{
		"path":  "../victim.txt",
		"edits": jsontext.Value(editsJSON),
	}, worktree, &types.Task{}, &executionState{}, nil)
	if !ok {
		t.Fatalf("expected the host edit to succeed, got failure: %s", result)
	}

	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read edited file: %v", err)
	}
	if string(data) != "y" {
		t.Errorf("host edit did not reach %s: got %q", target, string(data))
	}
	assertTreeEquals(t, base, []string{"victim.txt", "worktree"})
}

func TestExecuteTool_EditFile_Sandboxed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	content := "original content"
	testFile := filepath.Join(dir, "test.txt")
	if err := os.WriteFile(testFile, []byte(content), 0644); err != nil {
		t.Fatalf("write test file: %v", err)
	}

	te := newBareTestExecutor(t)
	var writtenPath, writtenContent string

	sandboxRead := func(_ context.Context, path string) ([]byte, error) {
		return os.ReadFile(filepath.Join(dir, path))
	}
	sandboxWrite := func(_ context.Context, path, c string) (int64, error) {
		writtenPath = path
		writtenContent = c
		fullPath := filepath.Join(dir, path)
		os.MkdirAll(filepath.Dir(fullPath), 0755)
		if err := os.WriteFile(fullPath, []byte(c), 0644); err != nil {
			return 0, err
		}
		return int64(len(c)), nil
	}

	editsJSON, _ := json.Marshal([]map[string]any{
		{"oldText": "original", "newText": "modified"},
	})

	result, ok := te.executeTool(t.Context(), "edit_file", map[string]any{
		"path":  "test.txt",
		"edits": jsontext.Value(editsJSON),
	}, dir, &types.Task{}, &executionState{sandboxRead: sandboxRead, sandboxWrite: sandboxWrite}, nil)
	if !ok {
		t.Fatalf("expected success, got failure: %s", result)
	}
	if writtenPath != "test.txt" {
		t.Errorf("expected path 'test.txt', got %q", writtenPath)
	}
	if writtenContent != "modified content" {
		t.Errorf("expected content 'modified content', got %q", writtenContent)
	}

	data, err := os.ReadFile(filepath.Join(dir, "test.txt"))
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(data) != "modified content" {
		t.Errorf("file content = %q, want 'modified content'", string(data))
	}
}
