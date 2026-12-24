package exec

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"mike/backend/types"
)

// --- tool families ---

// TestToolSandboxFamilies: the two families decide which tool calls a sandbox container runs, and
// they are decided by name alone: the sandbox badge on a card, and the read-only streaming path,
// both read these tables, so a name in the wrong family is a card that lies rather than a build
// failure.
func TestToolSandboxFamilies(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		sandboxable bool
		lsp         bool
	}{
		{name: "read_file", sandboxable: true},
		{name: "write_file", sandboxable: true},
		{name: "edit_file", sandboxable: true},
		{name: "bash", sandboxable: true},
		{name: "lsp_references", lsp: true},
		{name: "lsp_definition", lsp: true},
		{name: "lsp_hover", lsp: true},
		{name: "lsp_rename", lsp: true},
		{name: "request_review"},
		{name: "unknown_tool"},
		{name: ""},
	}

	for _, tt := range tests {
		if got := isSandboxableTool(tt.name); got != tt.sandboxable {
			t.Errorf("isSandboxableTool(%q) = %v, want %v", tt.name, got, tt.sandboxable)
		}
		if got := isLSPTool(tt.name); got != tt.lsp {
			t.Errorf("isLSPTool(%q) = %v, want %v", tt.name, got, tt.lsp)
		}
	}
}

// --- executeTool with sandbox callbacks ---

func TestExecuteTool_ReadFile_Sandboxed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testFile := filepath.Join(dir, "hello.txt")
	expectedContent := "hello from sandbox"
	if err := os.WriteFile(testFile, []byte(expectedContent), 0644); err != nil {
		t.Fatalf("write test file: %v", err)
	}

	te := newBareTestExecutor(t)

	sandboxRead := func(_ context.Context, path string) ([]byte, error) {
		// A sandbox path is relative to the worktree.
		return os.ReadFile(filepath.Join(dir, path))
	}

	result, ok := te.executeTool(t.Context(), "read_file", map[string]any{"path": "hello.txt"}, dir, &types.Task{}, &executionState{sandboxRead: sandboxRead}, nil)
	if !ok {
		t.Fatalf("expected success, got failure: %s", result)
	}
	if result != expectedContent {
		t.Errorf("expected %q, got %q", expectedContent, result)
	}
}

func TestExecuteTool_WriteFile_Sandboxed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	te := newBareTestExecutor(t)
	content := "hello 🙂"
	var writtenPath, writtenContent string

	sandboxWrite := func(_ context.Context, path, content string) (int64, error) {
		writtenPath = path
		writtenContent = content
		fullPath := filepath.Join(dir, path)
		os.MkdirAll(filepath.Dir(fullPath), 0755)
		if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
			return 0, err
		}
		return int64(len(content)), nil
	}

	result, ok, _, bytesWritten := te.executeToolAsking(t.Context(), "write_file", map[string]any{
		"path":    "test.txt",
		"content": content,
	}, dir, &types.Task{}, &executionState{sandboxWrite: sandboxWrite}, nil)
	if !ok {
		t.Fatalf("expected success, got failure: %s", result)
	}
	want := "Wrote " + strconv.Itoa(len([]byte(content))) + " bytes to test.txt"
	if result != want {
		t.Errorf("expected %q, got %q", want, result)
	}
	if bytesWritten == nil || *bytesWritten != int64(len([]byte(content))) {
		t.Errorf("confirmed bytes = %v, want %d", bytesWritten, len([]byte(content)))
	}
	if writtenPath != "test.txt" {
		t.Errorf("expected path 'test.txt', got %q", writtenPath)
	}
	if writtenContent != content {
		t.Errorf("expected content %q, got %q", content, writtenContent)
	}

	data, err := os.ReadFile(filepath.Join(dir, "test.txt"))
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(data) != content {
		t.Errorf("file content = %q, want %q", string(data), content)
	}
}

func TestExecuteTool_WriteFile_HostFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	te := newBareTestExecutor(t)

	// With no sandboxWrite callback, the write goes to the host.
	result, ok := te.executeTool(t.Context(), "write_file", map[string]any{
		"path":    "host.txt",
		"content": "hello host",
	}, dir, &types.Task{}, &executionState{}, nil)
	if !ok {
		t.Fatalf("expected success, got failure: %s", result)
	}
	if result != "Wrote 10 bytes to host.txt" {
		t.Errorf("expected 'Wrote 10 bytes to host.txt', got %q", result)
	}

	data, err := os.ReadFile(filepath.Join(dir, "host.txt"))
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(data) != "hello host" {
		t.Errorf("file content = %q, want 'hello host'", string(data))
	}
}

func TestExecuteTool_WriteFile_ZeroBytesMetadata(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	te := newBareTestExecutor(t)

	result, ok, _, bytesWritten := te.executeToolAsking(t.Context(), "write_file", map[string]any{
		"path":    "empty.txt",
		"content": "",
	}, dir, &types.Task{}, &executionState{}, nil)
	if !ok {
		t.Fatalf("expected success, got failure: %s", result)
	}
	if bytesWritten == nil || *bytesWritten != 0 {
		t.Errorf("confirmed bytes = %v, want an explicit zero", bytesWritten)
	}
}

func TestExecuteTool_WriteFile_WritesWhereThePathNames(t *testing.T) {
	t.Parallel()
	// The host write is the mirror of the host read: a relative path resolves against the
	// worktree, ".." and absolute paths name whatever they name, and the parent chain is
	// created as needed. A task that must not touch the host is a task whose project is
	// sandboxed, and that is refused before a callback is chosen.
	base := t.TempDir()
	worktree := filepath.Join(base, "a", "b", "worktree")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("create worktree dir: %v", err)
	}
	te := newBareTestExecutor(t)

	abs := filepath.Join(base, "absolute", "file.txt")
	for _, target := range []string{"deep/nested/dir/file.txt", "../escaped/evil.txt", abs} {
		result, ok := te.executeTool(t.Context(), "write_file", map[string]any{
			"path": target, "content": "written",
		}, worktree, &types.Task{}, &executionState{}, nil)
		if !ok {
			t.Fatalf("write_file(%q) failed: %s", target, result)
		}
		full := target
		if !filepath.IsAbs(full) {
			full = filepath.Join(worktree, target)
		}
		data, err := os.ReadFile(filepath.Clean(full))
		if err != nil {
			t.Errorf("write_file(%q) left nothing at %s: %v", target, filepath.Clean(full), err)
			continue
		}
		if string(data) != "written" {
			t.Errorf("write_file(%q) wrote %q", target, data)
		}
	}
	// Inside the worktree, only the path that was named there exists.
	assertTreeEquals(t, worktree, []string{"deep"})
}

// assertTreeEquals checks that dir contains exactly the given top-level entries.
// Used by the escape tests to prove a rejected write left no directory behind.
func assertTreeEquals(t *testing.T, dir string, want []string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %q: %v", dir, err)
	}
	got := make([]string, 0, len(entries))
	for _, e := range entries {
		got = append(got, e.Name())
	}
	slices.Sort(got)
	sorted := append([]string(nil), want...)
	slices.Sort(sorted)
	if len(got) != len(sorted) || strings.Join(got, "\x00") != strings.Join(sorted, "\x00") {
		t.Errorf("entries in %q = %v, want %v", dir, got, sorted)
	}
}

// TestExecuteTool_ConversationToolsAnswerTheModel answers from the conversation: these tools touch no file
// and no container, so the sentence and the success flag are the whole contract.
func TestExecuteTool_ConversationToolsAnswerTheModel(t *testing.T) {
	t.Parallel()
	te := newBareTestExecutor(t)
	cases := []struct {
		name   string
		tool   string
		args   map[string]any
		want   string
		wantOK bool
	}{
		{name: "request_review outside plan mode", tool: "request_review",
			args: map[string]any{"summary": "Renamed the flag and updated its callers."},
			want: "Task complete", wantOK: true},
		{name: "request_review with no summary", tool: "request_review", args: map[string]any{},
			want: "Error: summary is required", wantOK: false},
		{name: "request_review with a blank summary", tool: "request_review", args: map[string]any{"summary": "   "},
			want: "Error: summary is required", wantOK: false},
		{name: "request_review with a summary that is not text", tool: "request_review", args: map[string]any{"summary": 7},
			want: "Error: summary is required", wantOK: false},
		{name: "ask_question echoes the question", tool: "ask_question",
			args: map[string]any{"question": "What framework should I use?"},
			want: "What framework should I use?", wantOK: true},
		{name: "ask_question with no question", tool: "ask_question", args: map[string]any{"question": ""},
			want: "Error: question is required", wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, ok := te.executeTool(t.Context(), tc.tool, tc.args, "/tmp/worktree", &types.Task{}, &executionState{}, nil)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (result %q)", ok, tc.wantOK, result)
			}
			if result != tc.want {
				t.Errorf("result = %q, want %q", result, tc.want)
			}
		})
	}
}

// bridgeAttempts carries what one recovery case exercised: whether the latch fired and how many
// times the dying callback was asked.
type bridgeAttempts struct {
	recovered bool
	failed    int
}

// TestParseToolArgs covers the shapes a call's argument text arrives in, including the double-encoded
// object an agent may send.
func TestParseToolArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
		want map[string]any
	}{
		{name: "object", args: `{"path":"a.go"}`, want: map[string]any{"path": "a.go"}},
		{name: "no arguments", args: `{}`, want: map[string]any{}},
		{name: "empty", args: ``, want: map[string]any{}},
		{name: "encoded once more", args: strconv.Quote(`{"path":"b.go"}`), want: map[string]any{"path": "b.go"}},
		{name: "doubled opening brace", args: `{{"path":"c.go"}`, want: map[string]any{"path": "c.go"}},
		{name: "still arriving", args: `{"path":"d.go"`, want: map[string]any{}},
		{name: "encoded once more and still arriving", args: strconv.Quote(`{"path":"e.go"`),
			want: map[string]any{"raw": strconv.Quote(`{"path":"e.go"`)}},
		{name: "not arguments", args: `plain prose`, want: map[string]any{"raw": "plain prose"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseToolArgs(tc.args); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("parseToolArgs(%q) = %#v, want %#v", tc.args, got, tc.want)
			}
		})
	}
}
