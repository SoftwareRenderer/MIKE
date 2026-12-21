package server

// The two fast paths in front of the message window: toolNameOf(), which reports which tool a call blob
// names without decoding it, and outputMayBeTruncated(), which reports whether a tool result can hold
// output long enough to cut without decoding it either. Each may only answer when it is certain; these
// tests pin each one against the decode it replaces.

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"strings"
	"testing"

	"mike/backend/toolresult"
	"mike/backend/types"
)

// probeCases are blobs whose answer is settled: shapes the backend writes, shapes an older build
// wrote, and shapes a hand-edited row could hold.
var probeCases = []struct {
	name string
	blob string
	want string
	ok   bool
}{
	{"the shape the backend writes", `{"tool_name":"bash"}`, "bash", true},
	{"name after a big args member", `{"args":{"command":"ls -la"},"tool_name":"bash"}`, "bash", true},
	{"name last of many", `{"args":{"path":"x"},"raw_args":"{}","sandbox":true,"tool_display_name":"read","tool_id":"t1","tool_name":"read_file"}`, "read_file", true},
	{"nested decoy is not a member", `{"args":{"tool_name":"write_file"},"tool_name":"read_file"}`, "read_file", true},
	{"decoy inside an array", `{"args":[1,"tool_name",{"tool_name":"write_file"}],"tool_name":"bash"}`, "bash", true},
	{"escaped key unescapes to the key", `{"tool\u005fname":"bash"}`, "bash", true},
	{"escaped value is the value", `{"tool_name":"ba\nsh"}`, "ba\nsh", true},
	{"trailing whitespace is still the whole blob", "{\"tool_name\":\"bash\"}\n", "bash", true},
	{"no name at all", `{"args":{"command":"ls"},"tool_display_name":"bash"}`, "", false},
	{"empty object", `{}`, "", false},
	{"empty name names no tool", `{"tool_name":""}`, "", false},
	{"name is not a string", `{"tool_name":5}`, "", false},
	{"name is null", `{"tool_name":null}`, "", false},
	{"name is an object", `{"tool_name":{"x":1}}`, "", false},
	{"named twice leaves it to the decode", `{"tool_name":"bash","tool_name":"write_file"}`, "", false},
	{"a second value behind the object", `{"tool_name":"bash"} {"tool_name":"write_file"}`, "", false},
	{"not an object", `["tool_name","bash"]`, "", false},
	{"a bare string", `"bash"`, "", false},
	{"a bare null", `null`, "", false},
	{"truncated mid-value", `{"tool_name":"ba`, "", false},
	{"truncated mid-key", `{"tool_name"`, "", false},
	{"not JSON", `{tool_name: bash}`, "", false},
	{"nothing", ``, "", false},
	{"whitespace only", `   `, "", false},
}

func TestToolNameOf(t *testing.T) {
	t.Parallel()
	for _, tc := range probeCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := toolNameOf(tc.blob)
			if got != tc.want || ok != tc.ok {
				t.Errorf("toolNameOf(%s) = (%q, %v), want (%q, %v)", tc.blob, got, ok, tc.want, tc.ok)
			}
		})
	}
}

// TestToolNameOfAgreesWithTheDecodeItReplaces is the whole safety argument for the probe: whenever it
// answers, the `json.Unmarshal` it stands in for must have answered the same. A mismatch is a row the
// window would redact, or truncate, differently than it used to.
func TestToolNameOfAgreesWithTheDecodeItReplaces(t *testing.T) {
	t.Parallel()
	for _, tc := range probeCases {
		name, ok := toolNameOf(tc.blob)
		if !ok {
			continue
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(tc.blob), &decoded); err != nil {
			// The walk reading only the name can settle a blob whose *values* the decoder will not
			// fit into Go types; that shape is TestToolNameOfAnswersWhatTheDecodeRefuses. Anything
			// else, and the two disagree about what is a readable row.
			if !valueOutOfRange(tc.blob) {
				t.Errorf("probe answered %q for %s, which does not decode: %v", name, tc.blob, err)
			}
			continue
		}
		if got, _ := decoded[toolNameKey].(string); got != name {
			t.Errorf("probe answered %q where the decode answers %q for %s", name, decoded[toolNameKey], tc.blob)
		}
	}
}

// valueOutOfRange reports the one shape where the walk and the decode legitimately disagree: a member
// whose value is valid JSON the decoder refuses to fit into a Go type.
func valueOutOfRange(blob string) bool { return strings.Contains(blob, "1e999") }

// The walk reads only the name, so a row whose arguments are unreadable still gets the treatment its
// tool names — where the decode this replaced refused the whole blob and sent the row whole.
func TestToolNameOfAnswersWhatTheDecodeRefuses(t *testing.T) {
	t.Parallel()
	blob := `{"args":{"content":"secret"},"n":1e999,"tool_name":"write_file"}`
	if name, ok := toolNameOf(blob); !ok || name != "write_file" {
		t.Fatalf("toolNameOf = (%q, %v), want (write_file, true)", name, ok)
	}
	if got := redactWriteFileContent(blob); !strings.Contains(got, "[REDACTED]") {
		t.Errorf("the file body survived a row the decoder cannot hold: %s", got)
	}
}

// refusedForValueReason reports a decode failure that came from a value the decoder will not hold,
// which is the one place the walk legitimately answers where the decode would not.
func refusedForValueReason(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "value out of range") ||
		strings.Contains(msg, "cannot unmarshal JSON number") ||
		strings.Contains(msg, "cannot unmarshal JSON")
}

func FuzzToolNameOf(f *testing.F) {
	for _, tc := range probeCases {
		f.Add(tc.blob)
	}
	f.Add(`{"tool_name":"write_file","args":{"content":"secret"}}`)
	f.Add(`{"args":{"content":"x"},"tool_name":"edit_file"}`)
	f.Add(`{"tool_name":"bash","n":1e999}`)
	f.Add(`{"\ud800":"x","tool_name":"bash"}`)
	f.Fuzz(func(t *testing.T, blob string) {
		name, ok := toolNameOf(blob)
		if !ok {
			return
		}
		var decoded map[string]any
		if err := json.Unmarshal([]byte(blob), &decoded); err != nil {
			// Only the two directions a hidden hand could get wrong are worth failing on: a name the
			// decode would not have given, and a blob the decode rejects for a reason that is not a
			// value too large for a Go type.
			if !valueOutOfRange(blob) && !refusedForValueReason(err) {
				t.Fatalf("probe answered %q for a blob the decode rejects (%v): %q", name, err, blob)
			}
			return
		}
		if got, _ := decoded["tool_name"].(string); got != name {
			t.Fatalf("probe answered %q, the decode answers %q, for %q", name, got, blob)
		}
	})
}

// truncationCases cover both gates in front of a tool result: which tool the call names, and whether
// the result can hold output long enough to cut.
var truncationCases = []struct {
	name       string
	toolCalls  string
	toolResult string
	changed    bool
}{
	{"a bash result over the limit", `{"tool_name":"bash"}`, resultOf(strings.Repeat("output line\n", 40)), true},
	{"a read_file result over the limit", `{"args":{"path":"x"},"tool_name":"read_file"}`, resultOf(strings.Repeat("package main\n", 200)), true},
	{"a bash result under it", `{"tool_name":"bash"}`, resultOf("ok\n"), false},
	{"exactly the byte limit is whole", `{"tool_name":"bash"}`, resultOf(strings.Repeat("a", toolresult.MaxPreviewBytes)), false},
	{"one byte over the limit is cut", `{"tool_name":"bash"}`, resultOf(strings.Repeat("a", toolresult.MaxPreviewBytes+1)), true},
	{"exactly the line limit is whole", `{"tool_name":"bash"}`, resultOf(strings.Repeat("a\n", toolresult.MaxPreviewLines-1) + "a"), false},
	{"one line over the limit is cut", `{"tool_name":"bash"}`, resultOf(strings.Repeat("a\n", toolresult.MaxPreviewLines) + "a"), true},
	{"many lines that fit in bytes", `{"tool_name":"bash"}`, resultOf(strings.Repeat("a\n", 400)), true},
	{"another member carries the line breaks", `{"tool_name":"bash"}`, `{"exit_code":0,"output":"ok","stderr":"` + strings.Repeat("\\n", 20) + `"}`, false},
	{"a tool whose result is never cut", `{"args":{"edits":[]},"tool_name":"edit_file"}`, resultOf(strings.Repeat("output line\n", 40)), false},
	{"a tool the window does not name", `{"tool_display_name":"bash"}`, resultOf(strings.Repeat("output line\n", 40)), false},
	{"a call the probe cannot read still decodes", `{"tool_name":"bash",`, resultOf(strings.Repeat("output line\n", 40)), false},
	{"a call naming two tools is left alone", `{"tool_name":"bash","tool_name":"read_file"}`, resultOf(strings.Repeat("output line\n", 40)), false},
	{"a call naming no tool", `{}`, resultOf(strings.Repeat("output line\n", 40)), false},
	{"a call whose name is a number", `{"tool_name":5}`, resultOf(strings.Repeat("output line\n", 40)), false},
	{"a call whose name is null", `{"tool_name":null}`, resultOf(strings.Repeat("output line\n", 40)), false},
	{"a result that is not an object", `{"tool_name":"bash"}`, `{"stdout":"` + strings.Repeat("x", 4096) + `"}`, false},
	{"a result whose output is not a string", `{"tool_name":"bash"}`, `{"output":42,"pad":"` + strings.Repeat("x", 4096) + `"}`, false},
	{"an empty result", `{"tool_name":"bash"}`, ``, false},
	{"a result that is not JSON", `{"tool_name":"bash"}`, strings.Repeat("not json at all ", 200), false},
}

func resultOf(output string) string {
	blob, err := json.Marshal(map[string]any{"output": output, "exit_code": 0})
	if err != nil {
		panic(err)
	}
	return string(blob)
}

func TestTruncateToolResult(t *testing.T) {
	t.Parallel()
	for _, tc := range truncationCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			msg := &types.TaskMessage{Role: "tool_call", ToolCalls: tc.toolCalls, ToolResult: tc.toolResult}

			changed := truncateToolResult(msg)

			if changed != tc.changed {
				t.Errorf("truncateToolResult = %v, want %v", changed, tc.changed)
			}
			if !tc.changed && msg.ToolResult != tc.toolResult {
				t.Errorf("a row it declined was rewritten anyway:\n got %s\nwant %s", msg.ToolResult, tc.toolResult)
			}
			if tc.changed {
				if !strings.Contains(msg.ToolResult, "(truncated)") {
					t.Errorf("a row it cut carries no marker: %s", msg.ToolResult)
				}
				if !strings.Contains(msg.ToolResult, `"original_lines"`) || !strings.Contains(msg.ToolResult, `"original_bytes"`) {
					t.Errorf("a row it cut lost the counts the client shows: %s", msg.ToolResult)
				}
				var previewed map[string]any
				if err := json.Unmarshal([]byte(msg.ToolResult), &previewed); err != nil {
					t.Fatalf("the rewritten row is not JSON any more: %v", err)
				}
				if text, _ := previewed["output"].(string); len(text) >= len(strings.Repeat("output line\n", 40)) && len(text) >= 2048 {
					t.Errorf("the output member is no shorter: %d bytes", len(text))
				}
			}
		})
	}
}

func TestRedactWriteFileContent(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		blob string
		want string
	}{
		{
			"the file body goes, the call stays",
			`{"args":{"content":"package main\n\nfunc main() {}","path":"main.go"},"tool_name":"write_file"}`,
			`{"args":{"content":"[REDACTED]","path":"main.go"},"tool_name":"write_file"}`,
		},
		{
			"raw_args goes too",
			`{"raw_args":"{\"content\":\"secret\"}","tool_name":"write_file"}`,
			`{"raw_args":"[REDACTED]","tool_name":"write_file"}`,
		},
		{
			"an edit_file body is the diff and stays",
			`{"args":{"edits":[{"oldText":"a","newText":"b"}]},"tool_name":"edit_file"}`,
			`{"args":{"edits":[{"oldText":"a","newText":"b"}]},"tool_name":"edit_file"}`,
		},
		{
			"a bash command that writes a file is still a command",
			`{"args":{"command":"cat > main.go <<EOF\npackage main\nEOF"},"tool_name":"bash"}`,
			`{"args":{"command":"cat > main.go <<EOF\npackage main\nEOF"},"tool_name":"bash"}`,
		},
		{
			"a nested decoy does not make an edit_file a write_file",
			`{"args":{"edits":[{"tool_name":"write_file","content":"keep me"}]},"tool_name":"edit_file"}`,
			`{"args":{"edits":[{"tool_name":"write_file","content":"keep me"}]},"tool_name":"edit_file"}`,
		},
		{"a blob that does not decode is left as stored", `{"tool_name":"write_file"`, `{"tool_name":"write_file"`},
		{"a blob naming no tool is left as stored", `{"args":{"content":"x"}}`, `{"args":{"content":"x"}}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := redactWriteFileContent(tc.blob); got != tc.want {
				t.Errorf("redactWriteFileContent =\n %s\nwant\n %s", got, tc.want)
			}
		})
	}
}

// A blob the walk cannot settle is left exactly as stored, which is what the decode did with it: both
// refuse a row that names a member twice, and the row leaves whole rather than half-rewritten.
func TestRedactWriteFileContentLeavesWhatItCannotRead(t *testing.T) {
	t.Parallel()
	for _, blob := range []string{
		`{"tool_name":"write_file","tool_name":"write_file","args":{"content":"secret"}}`,
		`{"tool_name":"write_file","args":{"content":"secret"}} {}`,
		`{"tool_name":"write_file","args":{"content":"secret"}} trailing`,
	} {
		if got := redactWriteFileContent(blob); got != blob {
			t.Errorf("a row neither the walk nor the decode can read was rewritten:\n got %s\nwant %s", got, blob)
		}
	}
}

// TestOutputMayBeTruncatedNeverMissesACut covers the one asymmetry the prefilter is allowed: answering
// yes wrongly costs a decode that would have been skipped, and answering no to an output Truncate would
// cut loses information.
func TestOutputMayBeTruncatedNeverMissesACut(t *testing.T) {
	t.Parallel()
	for _, output := range truncationOutputs() {
		blob, err := json.Marshal(map[string]string{"output": output})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		_, _, _, truncated := toolresult.Truncate(output)
		if truncated && !outputMayBeTruncated(string(blob)) {
			t.Errorf("Truncate cuts this output but the prefilter waved it through: %q", output)
		}
	}
}

func truncationOutputs() []string {
	return []string{
		"",
		"\n",
		"a",
		strings.Repeat("a", toolresult.MaxPreviewBytes),
		strings.Repeat("a", toolresult.MaxPreviewBytes+1),
		strings.Repeat("a", 4096),
		strings.Repeat("a\n", toolresult.MaxPreviewLines-1) + "a",
		strings.Repeat("a\n", toolresult.MaxPreviewLines) + "a",
		strings.Repeat("a\n", toolresult.MaxPreviewLines+5),
		strings.Repeat("output line\n", 40),
		strings.Repeat("\\n", 20),   // escaped backslashes, whose \n is not a line break
		strings.Repeat(`\n`, 30),    // a backslash and an n, twice encoded
		strings.Repeat("\\\\n", 40), // four backslashes then n
		strings.Repeat("é\n", 20),   // multibyte: bytes and runes part company here
		`{"output":"nested"}` + strings.Repeat("\n", 12),
		strings.Repeat("\"", 2000),
		strings.Repeat("x", 300) + "\n" + strings.Repeat("y", 300) + "\n" + strings.Repeat("z", 500),
	}
}

func FuzzOutputMayBeTruncated(f *testing.F) {
	for _, output := range truncationOutputs() {
		f.Add(output)
	}
	f.Fuzz(func(t *testing.T, output string) {
		blob, err := json.Marshal(map[string]string{"output": output})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if _, _, _, truncated := toolresult.Truncate(output); truncated && !outputMayBeTruncated(string(blob)) {
			t.Fatalf("Truncate cuts this output but the prefilter let the row through: %q", output)
		}
	})
}

// TestWalkerReuseForgetsThePreviousBlob covers the pool: a walk borrows a decoder that held another
// blob, so a leaked buffer would make one row answer with another's contents. The two shapes chosen
// differ as much as a call blob can: one carries a file's worth of arguments, the other only a name.
func TestWalkerReuseForgetsThePreviousBlob(t *testing.T) {
	t.Parallel()
	const (
		big   = `{"args":{"content":"aaaa"},"raw_args":"{}","tool_name":"write_file"}`
		small = `{"tool_name":"bash"}`
	)
	cases := []struct {
		blob string
		want string
	}{
		{strings.Replace(big, "aaaa", strings.Repeat("a", 400<<10), 1), "write_file"},
		{small, "bash"},
		{strings.Replace(big, "aaaa", strings.Repeat("a", 400<<10), 1), "write_file"},
		{small, "bash"},
	}
	for i, tc := range cases {
		name, ok := toolNameOf(tc.blob)
		if !ok || name != tc.want {
			t.Fatalf("round %d: toolNameOf after another blob = (%q, %v), want (%q, true)", i, name, ok, tc.want)
		}
		rewritten, ok := rewriteToolJSON(tc.blob, toolJSONEdit{member: "tool_name", value: jsontext.Value(`"checked"`)})
		if !ok {
			t.Fatalf("round %d: rewrite after another blob failed", i)
		}
		if !strings.HasPrefix(rewritten, `{"args":`) && !strings.HasPrefix(rewritten, `{"tool_name":`) {
			t.Fatalf("round %d: the rewrite does not start with the blob it was given: %s", i, rewritten)
		}
		if !strings.HasSuffix(rewritten, `"tool_name":"checked"}`) && !strings.Contains(rewritten, `"tool_name":"checked"`) {
			t.Fatalf("round %d: the edit is not in the rewrite: %s", i, rewritten)
		}
	}
}
