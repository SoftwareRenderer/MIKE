package exec

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/types"

	"mike/pkg/bridge"
)

// TestExecuteTool_BridgeRecoveryRetriesEachToolCall: bridgeCases run the same retry over every
// callback a tool call can hold. Each installs a callback that answers with a bridge error and a
// recoverBridge that swaps in a working one. The read, exec and stream callbacks are re-read from
// live state, so those cases use a callback that fails every time: a retry that reused the
// snapshot the dispatch took would call it again and never answer. The write and the delegated
// edit are the opposite — the retry runs through the callback the call was dispatched with — so
// those refuse once and then do the work.
func TestExecuteTool_BridgeRecoveryRetriesEachToolCall(t *testing.T) {
	t.Parallel()
	type bridgeCase struct {
		name    string
		tool    string
		args    func(dir string) map[string]any
		prepare func(t *testing.T, dir string)
		// withOutput gives the call an output callback, which is what makes bash take its
		// streaming callback rather than the plain one; wantStreamed is what the UI must have seen.
		withOutput   bool
		wantStreamed string
		install      func(t *testing.T, st *executionState, dir string, a *bridgeAttempts)
		// want checks the answer and, where the call touched a file, the file.
		want func(t *testing.T, dir, result string, a *bridgeAttempts)
	}

	workingRead := func(dir string) readFunc {
		return func(_ context.Context, path string) ([]byte, error) {
			return os.ReadFile(filepath.Join(dir, path))
		}
	}
	workingWrite := func(dir string) writeFunc {
		return func(_ context.Context, path, content string) (int64, error) {
			if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0644); err != nil {
				return 0, err
			}
			return int64(len(content)), nil
		}
	}
	// dying is a callback on the connection that died: it fails every time, so a retry that reused
	// the snapshot the dispatch took keeps failing and the case goes red.
	dyingRead := func(bridgeErr error, a *bridgeAttempts) readFunc {
		return func(_ context.Context, _ string) ([]byte, error) {
			a.failed++
			return nil, fmt.Errorf("read: %w", bridgeErr)
		}
	}
	dyingWrite := func(bridgeErr error, a *bridgeAttempts, dir string) writeFunc {
		// Unlike the reader, the writer is the callback the call was dispatched with, so the retry
		// runs through this one: it refuses once, as a connection that died does, then writes.
		return func(_ context.Context, path, content string) (int64, error) {
			a.failed++
			if a.failed == 1 {
				return 0, fmt.Errorf("write: %w", bridgeErr)
			}
			if err := os.WriteFile(filepath.Join(dir, path), []byte(content), 0o644); err != nil {
				return 0, err
			}
			return int64(len(content)), nil
		}
	}

	cases := []bridgeCase{
		{
			name: "read_file",
			tool: "read_file",
			args: func(string) map[string]any { return map[string]any{"path": "hello.txt"} },
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello from sandbox"), 0o644); err != nil {
					t.Fatalf("seed file: %v", err)
				}
			},
			install: func(_ *testing.T, st *executionState, dir string, a *bridgeAttempts) {
				st.sandboxRead = dyingRead(bridge.ErrBrokenPipe, a)
				st.recoverBridge = func() bool { a.recovered = true; st.sandboxRead = workingRead(dir); return true }
			},
			want: func(t *testing.T, _, result string, a *bridgeAttempts) {
				if want := "hello from sandbox"; result != want {
					t.Errorf("result = %q, want %q", result, want)
				}
				if a.failed != 1 {
					t.Errorf("the dead reader was called %d times, want once", a.failed)
				}
			},
		},
		{
			name: "read_file client closed",
			tool: "read_file",
			args: func(string) map[string]any { return map[string]any{"path": "hello.txt"} },
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello from sandbox"), 0o644); err != nil {
					t.Fatalf("seed file: %v", err)
				}
			},
			install: func(_ *testing.T, st *executionState, dir string, a *bridgeAttempts) {
				// "client closed" is what Client.Close() answers with, when a sandbox was
				// recreated (an operating-mode change) and a call still holds the old client.
				st.sandboxRead = dyingRead(bridge.ErrClientClosed, a)
				st.recoverBridge = func() bool { a.recovered = true; st.sandboxRead = workingRead(dir); return true }
			},
			want: func(t *testing.T, _, result string, _ *bridgeAttempts) {
				if want := "hello from sandbox"; result != want {
					t.Errorf("result = %q, want %q", result, want)
				}
			},
		},
		{
			name: "read_file connection closed",
			tool: "read_file",
			args: func(string) map[string]any { return map[string]any{"path": "hello.txt"} },
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello from sandbox"), 0o644); err != nil {
					t.Fatalf("seed file: %v", err)
				}
			},
			install: func(_ *testing.T, st *executionState, dir string, a *bridgeAttempts) {
				// "connection closed" is what the readLoop hands pending requests when it exits.
				st.sandboxRead = dyingRead(bridge.ErrConnectionClosed, a)
				st.recoverBridge = func() bool { a.recovered = true; st.sandboxRead = workingRead(dir); return true }
			},
			want: func(t *testing.T, _, result string, _ *bridgeAttempts) {
				if want := "hello from sandbox"; result != want {
					t.Errorf("result = %q, want %q", result, want)
				}
			},
		},
		{
			name: "write_file",
			tool: "write_file",
			args: func(string) map[string]any {
				return map[string]any{"path": "test.txt", "content": "hello"}
			},
			install: func(_ *testing.T, st *executionState, dir string, a *bridgeAttempts) {
				st.sandboxWrite = dyingWrite(bridge.ErrBrokenPipe, a, dir)
				st.recoverBridge = func() bool { a.recovered = true; st.sandboxWrite = workingWrite(dir); return true }
			},
			want: func(t *testing.T, dir, result string, a *bridgeAttempts) {
				if want := "Wrote 5 bytes to test.txt"; result != want {
					t.Errorf("result = %q, want %q", result, want)
				}
				if a.failed != 2 {
					t.Errorf("the writer was called %d times, want the refusal and the retry", a.failed)
				}
				data, err := os.ReadFile(filepath.Join(dir, "test.txt"))
				if err != nil {
					t.Fatalf("read written file: %v", err)
				}
				if string(data) != "hello" {
					t.Errorf("file content = %q, want %q", data, "hello")
				}
			},
		},
		{
			name: "bash",
			tool: "bash",
			args: func(string) map[string]any { return map[string]any{"command": "echo hello"} },
			install: func(_ *testing.T, st *executionState, _ string, a *bridgeAttempts) {
				st.sandboxExec = func(_ context.Context, _ string, _ int64) (string, error) {
					a.failed++
					return "", fmt.Errorf("bash: send bash request: %w: %w", bridge.ErrNotDispatched, bridge.ErrBrokenPipe)
				}
				st.recoverBridge = func() bool {
					a.recovered = true
					st.sandboxExec = func(_ context.Context, _ string, _ int64) (string, error) {
						return "echo output", nil
					}
					return true
				}
			},
			want: func(t *testing.T, _, result string, a *bridgeAttempts) {
				if result != "echo output" {
					t.Errorf("unexpected result: %q", result)
				}
				if a.failed != 1 {
					t.Errorf("the dead exec was called %d times, want once", a.failed)
				}
			},
		},
		{
			name:         "bash streaming",
			tool:         "bash",
			args:         func(string) map[string]any { return map[string]any{"command": "echo hello"} },
			withOutput:   true,
			wantStreamed: "streamed line\n",
			install: func(_ *testing.T, st *executionState, _ string, a *bridgeAttempts) {
				st.sandboxExecStream = func(_ context.Context, _ string, _ int64, _ func(string)) (string, error) {
					a.failed++
					return "", fmt.Errorf("bash: send bash request: %w: %w", bridge.ErrNotDispatched, bridge.ErrBrokenPipe)
				}
				st.recoverBridge = func() bool {
					a.recovered = true
					st.sandboxExecStream = func(_ context.Context, _ string, _ int64, cb func(string)) (string, error) {
						if cb != nil {
							cb("streamed line\n")
						}
						return "streamed line\n", nil
					}
					return true
				}
			},
			want: func(t *testing.T, _, result string, a *bridgeAttempts) {
				if result != "streamed line\n" {
					t.Errorf("unexpected result: %q", result)
				}
				if a.failed != 1 {
					t.Errorf("the dead streaming exec was called %d times, want once", a.failed)
				}
			},
		},
		{
			name: "edit_file delegated",
			tool: "edit_file",
			args: func(string) map[string]any {
				return map[string]any{"path": "test.txt", "edits": jsontext.Value(`[{"oldText":"line two","newText":"modified two"}]`)}
			},
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte("line one\nline two\nline three"), 0o644); err != nil {
					t.Fatalf("seed file: %v", err)
				}
			},
			install: func(t *testing.T, st *executionState, dir string, a *bridgeAttempts) {
				failing := &sandboxEditRecorder{failN: 1}
				working := &sandboxEditRecorder{}
				st.sandboxEdit = failing.callback(dir)
				st.recoverBridge = func() bool {
					a.recovered = true
					st.sandboxEdit = working.callback(dir)
					return true
				}
			},
			want: func(t *testing.T, dir, result string, _ *bridgeAttempts) {
				if !strings.Contains(result, "Edited") {
					t.Errorf("unexpected result: %q", result)
				}
				data, err := os.ReadFile(filepath.Join(dir, "test.txt"))
				if err != nil {
					t.Fatalf("read edited file: %v", err)
				}
				if !strings.Contains(string(data), "modified two") {
					t.Errorf("file content = %q, want it to contain %q", data, "modified two")
				}
			},
		},
		{
			name: "edit_file read half",
			tool: "edit_file",
			args: func(string) map[string]any {
				return map[string]any{"path": "test.txt", "edits": jsontext.Value(`[{"oldText":"line two","newText":"modified two"}]`)}
			},
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte("line one\nline two\nline three"), 0o644); err != nil {
					t.Fatalf("seed file: %v", err)
				}
			},
			install: func(_ *testing.T, st *executionState, dir string, a *bridgeAttempts) {
				st.sandboxRead = dyingRead(bridge.ErrBrokenPipe, a)
				st.sandboxWrite = workingWrite(dir)
				st.recoverBridge = func() bool {
					a.recovered = true
					st.sandboxRead = workingRead(dir)
					st.sandboxWrite = workingWrite(dir)
					return true
				}
			},
			want: func(t *testing.T, dir, result string, _ *bridgeAttempts) {
				if !strings.Contains(result, "Edited") {
					t.Errorf("unexpected result: %q", result)
				}
				data, err := os.ReadFile(filepath.Join(dir, "test.txt"))
				if err != nil {
					t.Fatalf("read edited file: %v", err)
				}
				if !strings.Contains(string(data), "modified two") {
					t.Errorf("file content = %q, want it to contain %q", data, "modified two")
				}
			},
		},
		{
			name: "edit_file write half",
			tool: "edit_file",
			args: func(string) map[string]any {
				return map[string]any{"path": "test.txt", "edits": jsontext.Value(`[{"oldText":"line two","newText":"modified two"}]`)}
			},
			prepare: func(t *testing.T, dir string) {
				if err := os.WriteFile(filepath.Join(dir, "test.txt"), []byte("line one\nline two\nline three"), 0o644); err != nil {
					t.Fatalf("seed file: %v", err)
				}
			},
			install: func(_ *testing.T, st *executionState, dir string, a *bridgeAttempts) {
				st.sandboxRead = workingRead(dir)
				st.sandboxWrite = dyingWrite(bridge.ErrBrokenPipe, a, dir)
				st.recoverBridge = func() bool {
					a.recovered = true
					st.sandboxRead = workingRead(dir)
					st.sandboxWrite = workingWrite(dir)
					return true
				}
			},
			want: func(t *testing.T, dir, result string, a *bridgeAttempts) {
				if !strings.Contains(result, "Edited") {
					t.Errorf("unexpected result: %q", result)
				}
				if a.failed != 2 {
					t.Errorf("the writer was called %d times, want the refusal and the retry", a.failed)
				}
				data, err := os.ReadFile(filepath.Join(dir, "test.txt"))
				if err != nil {
					t.Fatalf("read edited file: %v", err)
				}
				if !strings.Contains(string(data), "modified two") {
					t.Errorf("file content = %q, want it to contain %q", data, "modified two")
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.prepare != nil {
				tc.prepare(t, dir)
			}
			te := newBareTestExecutor(t)
			state := &executionState{projectName: "test"}
			attempts := &bridgeAttempts{}
			tc.install(t, state, dir, attempts)

			var streamed []string
			var output func(toolID, text string)
			if tc.withOutput {
				output = func(_, text string) { streamed = append(streamed, text) }
			}
			result, ok := te.executeTool(t.Context(), tc.tool, tc.args(dir), dir, &types.Task{}, state, output)
			if !ok {
				t.Fatalf("expected success after recovery, got failure: %s", result)
			}
			if !attempts.recovered {
				t.Fatal("expected recoverBridge to be called")
			}
			if tc.wantStreamed != "" {
				if got := strings.Join(streamed, ""); got != tc.wantStreamed {
					t.Errorf("the live stream carried %q, want %q", got, tc.wantStreamed)
				}
			}
			tc.want(t, dir, result, attempts)
		})
	}
}

// TestExecuteTool_ReadFile_NoRecoveryOnNonBridgeError retries nothing when a callback fails for a reason
// that is not the bridge: the retry would repeat a command that already ran, and the model would get the
// error either way.
func TestExecuteTool_ReadFile_NoRecoveryOnNonBridgeError(t *testing.T) {
	t.Parallel()
	te := newBareTestExecutor(t)

	recoveryCalled := false
	state := &executionState{
		sandboxRead: func(_ context.Context, path string) ([]byte, error) {
			return nil, fmt.Errorf("file not found")
		},
		recoverBridge: func() bool {
			recoveryCalled = true
			return true
		},
	}

	result, ok := te.executeTool(t.Context(), "read_file", map[string]any{"path": "missing.txt"}, "/tmp/worktree", &types.Task{}, state, nil)
	if ok {
		t.Fatalf("expected failure, got success: %s", result)
	}
	if recoveryCalled {
		t.Fatal("recoverBridge should not be called for non-bridge errors")
	}
	if result != "Error: file not found" {
		t.Errorf("unexpected error: %q", result)
	}
}

func TestExecuteTool_Bash_NoRecoveryOnNonBridgeError(t *testing.T) {
	t.Parallel()
	te := newBareTestExecutor(t)

	execAttempts := 0
	sandboxExec := func(_ context.Context, command string, timeout int64) (string, error) {
		execAttempts++
		return "", fmt.Errorf("exit code 1")
	}

	recoveryCalled := false
	state := &executionState{
		sandboxExec: sandboxExec,
		recoverBridge: func() bool {
			recoveryCalled = true
			return true
		},
	}

	result, ok := te.executeTool(t.Context(), "bash", map[string]any{
		"command": "false",
	}, "/tmp/worktree", &types.Task{}, state, nil)
	if ok {
		t.Fatalf("expected failure, got success: %s", result)
	}
	if recoveryCalled {
		t.Fatal("recoverBridge should not be called for non-bridge errors")
	}
	if execAttempts != 1 {
		t.Errorf("expected 1 exec attempt, got %d", execAttempts)
	}
	if !strings.Contains(result, "exit code 1") {
		t.Errorf("unexpected result: %q", result)
	}
}

func TestExecuteTool_RecoveryReturnsFalse(t *testing.T) {
	t.Parallel()
	// recoverBridge reports that recovery failed, so the error propagates.
	te := newBareTestExecutor(t)

	state := &executionState{
		sandboxRead: func(_ context.Context, path string) ([]byte, error) {
			return nil, bridge.ErrBrokenPipe
		},
		recoverBridge: func() bool {
			return false // recovery failed
		},
	}

	result, ok := te.executeTool(t.Context(), "read_file", map[string]any{"path": "test.txt"}, "/tmp/worktree", &types.Task{}, state, nil)
	if ok {
		t.Fatalf("expected failure when recovery returns false, got success: %s", result)
	}
	if result != "Error: broken pipe" {
		t.Errorf("unexpected error: %q", result)
	}
}

func TestExecuteTool_Bash_DoesNotRetryUnknownOutcome(t *testing.T) {
	t.Parallel()
	te := newBareTestExecutor(t)

	execAttempts := 0
	recoveryCalled := false
	state := &executionState{
		sandboxExec: func(_ context.Context, _ string, _ int64) (string, error) {
			execAttempts++
			return "partial output", fmt.Errorf("bash: %w: %w", bridge.ErrOutcomeUnknown, bridge.ErrBrokenPipe)
		},
		recoverBridge: func() bool {
			recoveryCalled = true
			return true
		},
	}

	result, ok := te.executeTool(t.Context(), "bash", map[string]any{
		"command": "echo uncertain",
	}, "/tmp/worktree", &types.Task{}, state, nil)
	if ok {
		t.Fatalf("expected failure for an unknown outcome, got success: %s", result)
	}
	if execAttempts != 1 {
		t.Errorf("exec attempts = %d, want 1; an uncertain command must not be rerun", execAttempts)
	}
	if recoveryCalled {
		t.Fatal("recoverBridge must not be called for an unknown outcome")
	}
	if !strings.Contains(result, "outcome unknown") || !strings.Contains(result, "partial output") {
		t.Errorf("result = %q, want the unknown outcome and captured output", result)
	}
}
