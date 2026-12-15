package exec

import (
	"strings"
	"testing"

	"mike/backend/types"
)

// TestExecuteTool_BashStripsANSI removes the escape sequences a build or a test runner prints, on the way
// to the model and to the card — on the failing path as well as the succeeding one, which is the half that
// would otherwise keep them.
func TestExecuteTool_BashStripsANSI(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		command string
		wantOK  bool
		wants   []string
	}{
		{
			name:    "succeeding command",
			command: "printf '\x1b[1m\x1b[30m\x1b[46m RUN \x1b[49m\x1b[39m\x1b[22m \x1b[36mv4.1.10\n'",
			wantOK:  true,
			wants:   []string{"RUN", "v4.1.10"},
		},
		{
			name:    "failing command",
			command: "printf '\\x1b[31mERROR\\x1b[0m something failed\\n'; exit 1",
			wantOK:  false,
			wants:   []string{"ERROR"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			te := newBareTestExecutor(t)
			result, ok := te.executeTool(t.Context(), "bash", map[string]any{
				"command": tc.command,
				"timeout": float64(5),
			}, t.TempDir(), &types.Task{}, &executionState{}, nil)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v (result %q)", ok, tc.wantOK, result)
			}
			if strings.Contains(result, "\x1b") {
				t.Errorf("ANSI escape codes survived: %q", result)
			}
			for _, want := range tc.wants {
				if !strings.Contains(result, want) {
					t.Errorf("output lost %q: %q", want, result)
				}
			}
		})
	}
}

// TestStripANSI is one table over every escape shape a real terminal emits, because the
// function is a single pure scanner and each shape is one more branch of it: SGR colors
// (including 256-color and 24-bit), cursor movement, erase-line, OSC window titles with
// both terminators, single-byte escapes, truncated sequences at end of string, and the
// things that must survive — tabs, CRs, newlines and non-ASCII text. Progress bars and
// test-runner output are the real inputs, so both the noise and the payload come from there.
func TestStripANSI(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty", in: "", want: ""},
		{name: "no ANSI", in: "hello world\nline two", want: "hello world\nline two"},
		{
			name: "bold and color", // \x1b[1m bold, \x1b[31m red, \x1b[0m reset
			in:   "\x1b[1m\x1b[31mERROR\x1b[0m", want: "ERROR",
		},
		{
			name: "vitest banner", // real-world: \x1b[1m\x1b[30m\x1b[46m RUN \x1b[49m\x1b[39m\x1b[22m \x1b[36mv4.1.10
			in:   "\x1b[1m\x1b[30m\x1b[46m RUN \x1b[49m\x1b[39m\x1b[22m \x1b[36mv4.1.10", want: " RUN  v4.1.10",
		},
		{
			name: "multiple lines",
			in:   "\x1b[32mPASS\x1b[0m test1\n\x1b[31mFAIL\x1b[0m test2\nplain line",
			want: "PASS test1\nFAIL test2\nplain line",
		},
		{name: "OSC title terminated by BEL", in: "\x1b]0;My Title\x07hello", want: "hello"},
		{name: "OSC title terminated by ST", in: "\x1b]0;Title\x1b\\hello", want: "hello"},
		{
			name: "single-byte escapes", // \x1bH home, \x1bM reverse index
			in:   "\x1bH\x1bMstart", want: "start",
		},
		{name: "truncated sequence at end", in: "hello\x1b[31", want: "hello"},
		{name: "bare escape at end", in: "hello\x1b", want: "hello"},
		{
			name: "cursor movement", // \x1b[2A up 2, \x1b[10C forward 10
			in:   "\x1b[2Aline1\x1b[10Cline2", want: "line1line2",
		},
		{
			name: "mixed npm output",
			in:   "\x1b[1;34mnpm\x1b[0m run \x1b[1mtest\x1b[0m\n\x1b[32m✓\x1b[0m passed\n\x1b[33m⚠\x1b[0m warning",
			want: "npm run test\n✓ passed\n⚠ warning",
		},
		{
			name: "non-ANSI specials are preserved",
			in:   "tab\there\nnewline\r\r\nunicode: \u00e9\u00e8\u00ea",
			want: "tab\there\nnewline\r\r\nunicode: \u00e9\u00e8\u00ea",
		},
		{name: "256-color CSI", in: "\x1b[38;5;196mred\x1b[0m", want: "red"},
		{name: "24-bit color CSI", in: "\x1b[38;2;255;128;0morange\x1b[0m", want: "orange"},
		{name: "256-color background", in: "\x1b[48;5;27mhighlighted\x1b[0m", want: "highlighted"},
		{name: "erase line", in: "\x1b[2Kprogress: 50%", want: "progress: 50%"},
		{
			name: "progress bar keeps its carriage return",
			in:   "\x1b[2K\r\x1b[32m✓\x1b[0m done", want: "\r✓ done",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripANSI(tc.in); got != tc.want {
				t.Errorf("stripANSI(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
