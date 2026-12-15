package exec

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"mike/backend/types"
	"mike/pkg/procterm"
)

func TestNormalizeBashTimeout(t *testing.T) {
	for _, tc := range []struct{ in, want time.Duration }{
		{0, defaultBashTimeout}, // unset → default
		{-3 * time.Second, defaultBashTimeout},
		{30 * time.Second, 30 * time.Second},
		{maxBashTimeout, maxBashTimeout},
		{9999 * time.Second, maxBashTimeout}, // clamped
	} {
		if got := normalizeBashTimeout(tc.in); got != tc.want {
			t.Errorf("normalizeBashTimeout(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestExecCommandStream_HonoursTimeout stops a command that never exits by the timeout argument, instead
// of pinning it in the bash tool until the task is stopped.
func TestExecCommandStream_HonoursTimeout(t *testing.T) {
	start := time.Now()
	out, err := execCommandStream(t.Context(), t.TempDir(), "echo working; sleep 30", time.Second, nil)
	elapsed := time.Since(start)

	if elapsed > 4*time.Second {
		t.Errorf("took %v; the timeout argument must kill the command at ~1s", elapsed)
	}
	if err == nil {
		t.Fatalf("expected a timeout error, got output %q", out)
	}
	if !strings.Contains(err.Error(), "timed out after 1s") {
		t.Errorf("error should name the timeout, got %q", err)
	}
	// Output produced before the kill is still reported.
	if !strings.Contains(out, "working") {
		t.Errorf("output before the timeout was lost: %q", out)
	}
}

// TestExecCommandStream_BackgroundChildDoesNotHang returns a command that detaches a child
// (`npm run dev &`) as soon as the command itself exits: the child holds the pipe write ends, so waiting
// for EOF would hang forever.
func TestExecCommandStream_BackgroundChildDoesNotHang(t *testing.T) {
	start := time.Now()
	// Short sleep: the detached child would otherwise linger in the test env.
	out, err := execCommandStream(t.Context(), t.TempDir(), "echo ready; sleep 5 &", 10*time.Second, nil)
	elapsed := time.Since(start)

	if elapsed > 3*time.Second {
		t.Errorf("took %v with a detached child; the drain must stay bounded", elapsed)
	}
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "ready") {
		t.Errorf("output lost: %q", out)
	}
}

// TestExecCommandStream_KillsProcessGroupOnTimeout kills the whole process group: stopping only the direct
// child leaves grandchildren running with the pipes still open — the exact shape of the "still running"
// report.
func TestExecCommandStream_KillsProcessGroupOnTimeout(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	command := fmt.Sprintf("sleep 60 & echo $! > %s; wait", pidFile)

	_, err := execCommandStream(t.Context(), dir, command, time.Second, nil)
	if err == nil {
		t.Fatal("expected a timeout error")
	}

	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read grandchild pid file: %v", err)
	}
	var pid int
	if _, err := fmt.Sscanf(strings.TrimSpace(string(data)), "%d", &pid); err != nil {
		t.Fatalf("parse pid %q: %v", data, err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for {
		if procterm.ProcessGone(pid) {
			return // grandchild is gone — the group was killed
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild pid %d survived the timeout — only the direct child was killed", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestExecCommandStream_StreamsLinesInOrder(t *testing.T) {
	dir := t.TempDir()
	var streamed []string
	out, err := execCommandStream(t.Context(), dir,
		"echo one; echo two >&2; echo three", 10*time.Second, func(text string) { streamed = append(streamed, text) })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "one") || !strings.Contains(out, "two") || !strings.Contains(out, "three") {
		t.Errorf("combined output missing lines: %q", out)
	}
	joined := strings.Join(streamed, "")
	for _, want := range []string{"one\n", "three\n"} {
		if !strings.Contains(joined, want) {
			t.Errorf("streamed lines missing %q: %q", want, joined)
		}
	}
	if strings.Index(joined, "one\n") > strings.Index(joined, "three\n") {
		t.Errorf("streamed lines out of order: %q", joined)
	}
}

func TestExecCommandStream_UsesWorktreeDir(t *testing.T) {
	dir := t.TempDir()
	out, err := execCommandStream(t.Context(), dir, "pwd", 10*time.Second, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// macOS resolves /var → /private/var in pwd; compare on the basename.
	if !strings.HasSuffix(strings.TrimSpace(out), filepath.Base(dir)) {
		t.Errorf("ran in %q, want %q", strings.TrimSpace(out), dir)
	}
}

// TestExecCommandStream_TrailingLineWithoutNewline reports a command whose last line has no newline.
func TestExecCommandStream_TrailingLineWithoutNewline(t *testing.T) {
	var streamed []string
	out, err := execCommandStream(t.Context(), t.TempDir(), "printf 'no-newline'", 10*time.Second,
		func(text string) { streamed = append(streamed, text) })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out != "no-newline" {
		t.Errorf("output = %q, want %q", out, "no-newline")
	}
	if len(streamed) != 1 || streamed[0] != "no-newline\n" {
		t.Errorf("streamed = %q, want one line 'no-newline\\n'", streamed)
	}
}

// TestExecuteTool_Bash_DirectTimeout tells the model, end to end through executeTool, that the command
// timed out.
func TestExecuteTool_Bash_DirectTimeout(t *testing.T) {
	te := newBareTestExecutor(t)
	result, ok := te.executeTool(t.Context(), "bash", map[string]any{
		"command": "sleep 30",
		"timeout": float64(1),
	}, t.TempDir(), &types.Task{}, &executionState{}, nil)
	if ok {
		t.Fatalf("expected failure, got success: %s", result)
	}
	if !strings.Contains(result, "timed out after 1s") {
		t.Errorf("expected a timeout message, got %q", result)
	}
}

// TestExecCommandStream_EnvIsAllowlisted gives host-mode tool commands the allowlisted environment: they
// are LLM-driven, so the server's MIKE_* secrets must never reach them, where a prompt-injected
// `curl …?d=$(env)` would exfiltrate the key that decrypts the stored provider keys.
func TestExecCommandStream_EnvIsAllowlisted(t *testing.T) {
	t.Setenv("MIKE_ENCRYPTION_KEY", "s3cret-encryption-key")

	out, err := execCommandStream(t.Context(), t.TempDir(),
		"echo key=[${MIKE_ENCRYPTION_KEY}] path=[${#PATH}] prompt=[${GIT_TERMINAL_PROMPT}]",
		10*time.Second, nil)
	if err != nil {
		t.Fatalf("execCommandStream: %v (%s)", err, out)
	}
	if strings.Contains(out, "s3cret") {
		t.Errorf("server secret leaked into the tool environment: %q", out)
	}
	// PATH is allowlisted (binaries must resolve) and the credential-prompt
	// guard is passed through as an extra.
	if strings.Contains(out, "path=[0]") || !strings.Contains(out, "prompt=[0]") {
		t.Errorf("allowlisted env incomplete (want non-empty PATH and GIT_TERMINAL_PROMPT=0): %q", out)
	}
}
