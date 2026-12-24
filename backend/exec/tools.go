package exec

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"mike/backend/sandbox"
	"mike/backend/toolresult"
	"mike/backend/types"

	"mike/pkg/bridge"
	"mike/pkg/bridge/protocol"
	"mike/pkg/logging"
)

// execFunc runs a shell command. Provided by the sandbox in container mode. timeoutSecs is the bridge's
// unit — whole seconds — so it stays an int64 where a time.Duration would read as nanoseconds.
type execFunc func(ctx context.Context, command string, timeoutSecs int64) (string, error)

// execStreamFunc runs a shell command with streaming output.
// outputCallback is called for each chunk of output as it arrives; timeoutSecs is execFunc's unit.
type execStreamFunc func(ctx context.Context, command string, timeoutSecs int64, outputCallback func(text string)) (string, error)

// readFunc reads a file. Provided by the sandbox in container mode.
type readFunc func(ctx context.Context, path string) ([]byte, error)

// writeFunc writes a file and returns the number of bytes confirmed on disk.
// Provided by the sandbox in container mode.
type writeFunc func(ctx context.Context, path, content string) (int64, error)

// editFunc applies text replacements to a file atomically in the sandbox.
// Provided by the sandbox in container mode; nil means fall back to read+edit+write.
type editFunc func(ctx context.Context, path string, edits []protocol.Edit) error

// captureOutput reads a command's whole output stream up to toolresult.MaxCaptureBytes: the
// bridge hands over everything a command printed, and the host bash path stops at the same limit.
func captureOutput(taskID string, r io.Reader) string {
	sink := toolresult.NewCapture()
	_, _ = io.Copy(sink, r)
	return capturedText(taskID, sink)
}

// capturedText is what the capture hands to the model, plus one report to the operator when bytes
// were dropped: the marker in the text is read by the model, the log line by whoever is asked why a
// command's output stops mid-stream.
func capturedText(taskID string, sink *toolresult.Capture) string {
	if truncated, dropped := sink.Truncated(); truncated {
		logging.For(logging.Tools).With(logging.TaskID, taskID).Warnf(
			"dropped %d bytes of tool output beyond the %d byte cap", dropped, toolresult.MaxCaptureBytes)
	}
	return sink.String()
}

// readFileCapped refuses a file it cannot hold instead of learning halfway through. The limit is
// the bridge's own, so a sandboxed and an unsandboxed task read the same set of files; the copy
// carries the bound, not the stat, because a file can grow in between.
func readFileCapped(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > protocol.MaxReadBytes {
		return nil, fmt.Errorf("%w: %s is %d bytes, limit %d",
			protocol.ErrResponseTooLarge, path, info.Size(), protocol.MaxReadBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, protocol.MaxReadBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > protocol.MaxReadBytes {
		return nil, fmt.Errorf("%w: %s passed the limit of %d bytes mid-read",
			protocol.ErrResponseTooLarge, path, protocol.MaxReadBytes)
	}
	return data, nil
}

// makeSandboxCallbacks creates exec/read/write/edit callbacks that route through
// the sandbox agent client inside a container. taskID reaches no decision here: it is
// the attribute every report from these callbacks carries.
func makeSandboxCallbacks(taskID string, client *bridge.Client) (execFunc, execStreamFunc, readFunc, writeFunc, editFunc) {
	execCb := func(ctx context.Context, command string, timeout int64) (string, error) {
		holder, err := client.Bash(ctx, command, timeout)
		if err != nil {
			return "", fmt.Errorf("bash: %w", err)
		}
		out := captureOutput(taskID, holder.Output())
		exitCode := <-holder.ExitCode()
		if err := holder.Err(); err != nil {
			return out, err
		}
		if exitCode != 0 {
			return out, fmt.Errorf("exit code %d", exitCode)
		}
		return out, nil
	}
	execStreamCb := func(ctx context.Context, command string, timeout int64, outputCallback func(text string)) (string, error) {
		holder, err := client.Bash(ctx, command, timeout)
		if err != nil {
			return "", fmt.Errorf("bash: %w", err)
		}
		sink := toolresult.NewCapture()
		streamReader := holder.Output()
		scanner := bufio.NewScanner(streamReader)
		for scanner.Scan() {
			line := scanner.Text() + "\n"
			_, _ = sink.Write([]byte(line))
			if outputCallback != nil {
				outputCallback(line)
			}
		}
		exitCode := <-holder.ExitCode()
		if err := holder.Err(); err != nil {
			return capturedText(taskID, sink), err
		}
		if exitCode != 0 {
			return capturedText(taskID, sink), fmt.Errorf("exit code %d", exitCode)
		}
		return capturedText(taskID, sink), nil
	}
	readCb := func(ctx context.Context, path string) ([]byte, error) {
		content, _, err := client.ReadFile(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("read: %w", err)
		}
		return []byte(content), nil
	}
	writeCb := func(ctx context.Context, path, content string) (int64, error) {
		n, err := client.WriteFile(ctx, path, content)
		if err != nil {
			return 0, fmt.Errorf("write: %w", err)
		}
		return n, nil
	}
	editCb := func(ctx context.Context, path string, edits []protocol.Edit) error {
		_, err := client.EditFile(ctx, path, edits)
		if err != nil {
			return fmt.Errorf("edit: %w", err)
		}
		return nil
	}
	return execCb, execStreamCb, readCb, writeCb, editCb
}

// executeToolAsking dispatches one tool call and reports the question an MCP server asked instead of
// running it, plus the confirmed byte count for a successful write_file. It also clears the
// bridge-recovery latch a success earns: a healthy call proves the
// bridge is healthy, or unused. The clear is why this wrapper exists — those attempts are
// taskMu-guarded, and the runner has no way to take that lock.
func (te *TaskExecutor) executeToolAsking(ctx context.Context, name string, args map[string]any, worktreePath string, task *types.Task, state *executionState, outputCallback func(toolID string, text string)) (string, bool, *mcpAsk, *int64) {
	result, ok, ask, bytesWritten := te.tools.run(ctx, name, args, worktreePath, task, state, outputCallback)
	if ok && state != nil && state.sandbox().recoverBridge != nil {
		te.resetBridgeRecoveryAttempts(state)
	}
	return result, ok, ask, bytesWritten
}

// doubleEncodedText returns the text a JSON string holds: some agents send their argument object
// encoded once more. ok is false when s is not a non-empty JSON string.
func doubleEncodedText(s string) (string, bool) {
	var inner string
	if err := json.Unmarshal([]byte(s), &inner); err != nil || inner == "" {
		return "", false
	}
	return inner, true
}

// parseToolArgs turns a call's argument text into the map the tool runs on. Nothing a rejected decode
// wrote is handed on: the reader fills its destination as it goes, so a text that fails part way
// leaves a map holding the members it reached, and a tool must not run on those.
func parseToolArgs(s string) map[string]any {
	result := make(map[string]any)
	s = strings.TrimSpace(s)
	if s == "" || s == "{}" {
		return result
	}
	err := json.Unmarshal([]byte(s), &result)
	if err == nil {
		return result
	}
	result = make(map[string]any)
	if inner, ok := doubleEncodedText(s); ok {
		var unwrapped map[string]any
		if err3 := json.Unmarshal([]byte(inner), &unwrapped); err3 == nil {
			return unwrapped
		}
	}
	if len(s) > 1 && s[0] == '{' && s[1] == '{' {
		var trimmedArgs map[string]any
		if err4 := json.Unmarshal([]byte(s[1:]), &trimmedArgs); err4 == nil {
			return trimmedArgs
		}
	}
	// A call whose arguments are still arriving decodes as nothing: `"{"` or `"{"path":"`. No log line is
	// written for those.
	if len(s) >= 1 && s[0] == '{' && s[len(s)-1] != '}' {
		return result
	}
	logging.For(logging.Tools).Warnf("failed to parse args: %v (raw: %q)", err, s)
	return map[string]any{"raw": s}
}

// maxEchoedArgsBytes bounds what of a call's own arguments is quoted back to the model.
const maxEchoedArgsBytes = 200

// unparseableToolArgs is the answer for a tool call whose arguments could not be decoded.
func unparseableToolArgs(rawArgs string, parsed map[string]any) string {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" || len(parsed) > 0 || jsontext.Value(trimmed).IsValid() {
		return ""
	}
	offset := 0
	var probe any
	if err := json.Unmarshal([]byte(trimmed), &probe); err != nil {
		if syn, ok := errors.AsType[*jsontext.SyntacticError](err); ok {
			offset = int(syn.ByteOffset)
		}
	}
	echo, more := trimmed, ""
	if len(echo) > maxEchoedArgsBytes {
		echo = strings.ToValidUTF8(echo[:maxEchoedArgsBytes], "")
		more = "... (truncated)"
	}
	return fmt.Sprintf("Error: the tool call's arguments are not valid JSON (broken at offset %d of %d bytes), so nothing ran. "+
		"What arrived: %q%s\nSend the call again with complete, valid JSON arguments.", offset, len(trimmed), echo, more)
}

// normalizePath strips the sandbox mount prefix from absolute paths, so a path written the way the
// container sees it names the same file on both sides. A relative path is returned as-is and
// resolved against the worktree by the caller; any other absolute path stays absolute.
func normalizePath(projectName, path string) string {
	cleaned := filepath.Clean(path)
	if !filepath.IsAbs(cleaned) {
		return cleaned
	}
	// Strip sandbox mount prefix: /home/sandbox/<projectName>/…
	if rel, ok := sandbox.TrimMountPrefix(projectName, cleaned); ok {
		return rel
	}
	// Other absolute paths are what they name.
	return cleaned
}

// findSymbolInText searches file content for an identifier and returns its LSP position (0-indexed line and
// character). It matches whole words, so a longer identifier containing it does not answer.
func findSymbolInText(content, symbol string) map[string]any {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		idx := findWordIndex(line, symbol)
		if idx >= 0 {
			return map[string]any{"line": i, "character": idx}
		}
	}
	return nil
}

// findWordIndex gives the start position of a word in a line, matching whole words only, or -1.
func findWordIndex(line, word string) int {
	for i := 0; i <= len(line)-len(word); i++ {
		if line[i:i+len(word)] == word {
			beforeOK := i == 0 || !types.IsWordByte(line[i-1])
			afterOK := i+len(word) >= len(line) || !types.IsWordByte(line[i+len(word)])
			if beforeOK && afterOK {
				return i
			}
		}
	}
	return -1
}

// formatLSPResponse formats a raw LSP JSON response into a human-readable string.
func formatLSPResponse(response jsontext.Value, method string, worktreePath string) string {
	var envelope lspEnvelope
	if err := json.Unmarshal(response, &envelope); err != nil {
		return string(response)
	}
	if envelope.Error != nil {
		return envelope.errText()
	}
	if !envelope.hasResult() {
		return "(no result)"
	}
	var result any
	if err := json.Unmarshal(envelope.Result, &result); err != nil {
		return string(envelope.Result)
	}

	switch method {
	case "textDocument/references":
		return formatLocationArray(result, worktreePath)
	case "textDocument/definition":
		return formatDefinitionResult(result, worktreePath)
	case "textDocument/hover":
		return formatHoverResult(result)
	default:
		data, _ := json.Marshal(result, jsontext.WithIndent("  "))
		return string(data)
	}
}

// formatLocationArray formats an array of LSP Location objects as a reference list.
func formatLocationArray(result any, worktreePath string) string {
	locs, ok := result.([]any)
	if !ok {
		data, _ := json.Marshal(result, jsontext.WithIndent("  "))
		return string(data)
	}
	if len(locs) == 0 {
		return "No references found"
	}

	var buf strings.Builder
	fmt.Fprintf(&buf, "Found %d references:\n", len(locs))
	for i, locAny := range locs {
		loc, ok := locAny.(map[string]any)
		if !ok {
			continue
		}
		rel, line, character := locationOf(loc, worktreePath)
		fmt.Fprintf(&buf, "  %d. %s:%d:%d\n", i+1, rel, line, character)
	}
	return buf.String()
}

// formatDefinitionResult formats a definition answer: a Location, a Location[] or a LocationLink[].
func formatDefinitionResult(result any, worktreePath string) string {
	switch v := result.(type) {
	case map[string]any:
		rel, line, character := locationOf(v, worktreePath)
		return fmt.Sprintf("Definition found at %s:%d:%d", rel, line, character)
	case []any:
		if len(v) == 0 {
			return "No definition found"
		}
		var buf strings.Builder
		fmt.Fprintf(&buf, "Found %d definition(s):\n", len(v))
		for i, locAny := range v {
			loc, ok := locAny.(map[string]any)
			if !ok {
				continue
			}
			rel, line, character := locationOf(loc, worktreePath)
			fmt.Fprintf(&buf, "  %d. %s:%d:%d\n", i+1, rel, line, character)
		}
		return buf.String()
	default:
		data, _ := json.Marshal(result, jsontext.WithIndent("  "))
		return string(data)
	}
}

// locationOf reads one LSP Location, or a LocationLink by the range it targets — a definition answer
// carries either, and a reference answer can carry either. LSP counts lines and characters from zero,
// so the pair comes back ready to print for a person.
func locationOf(loc map[string]any, worktreePath string) (rel string, line, character int) {
	uri, _ := loc["uri"].(string)
	rangeMap, _ := loc["range"].(map[string]any)
	if rangeMap == nil {
		rangeMap, _ = loc["targetSelectionRange"].(map[string]any)
	}
	start, _ := rangeMap["start"].(map[string]any)
	lineF, _ := start["line"].(float64)
	charF, _ := start["character"].(float64)

	rel, _ = filepath.Rel(worktreePath, strings.TrimPrefix(uri, "file://"))
	return rel, int(lineF) + 1, int(charF) + 1
}

// formatHoverResult formats one hover answer.
func formatHoverResult(result any) string {
	hover, ok := result.(map[string]any)
	if !ok {
		data, _ := json.Marshal(result, jsontext.WithIndent("  "))
		return string(data)
	}

	contents, _ := hover["contents"].(map[string]any)
	if contents == nil {
		return "No hover information available"
	}

	// A MarkupContent object { kind, value } is the usual answer.
	if kind, ok := contents["kind"].(string); ok {
		value, _ := contents["value"].(string)
		return fmt.Sprintf("[%s]\n%s", kind, value)
	}

	// MarkupContent arriving as a plain string carries no kind.
	if value, ok := contents["value"].(string); ok {
		return value
	}

	// Anything else is marshalled whole.
	data, _ := json.Marshal(contents, jsontext.WithIndent("  "))
	return string(data)
}

// stripANSI removes ANSI escape sequences from terminal output: CSI (\x1b[...m), OSC (\x1b]...\x07) and
// single-byte escapes (\x1bH). A CSI final byte is in the range 0x40–0x7E (@ through ~).
func stripANSI(s string) string {
	var buf strings.Builder
	buf.Grow(len(s))
	i := 0
	for i < len(s) {
		if s[i] == '\x1b' {
			i++
			if i < len(s) && s[i] == '[' {
				// CSI sequence — skip parameters/intermediates until final byte (>= 0x40)
				i++
				for i < len(s) && s[i] < '@' {
					i++
				}
				if i < len(s) {
					i++ // skip the final byte
				}
			} else if i < len(s) && s[i] == ']' {
				// OSC sequence — skip until ST (\x1b\\ or \x07)
				i++
				for i < len(s) {
					if s[i] == '\x1b' && i+1 < len(s) && s[i+1] == '\\' {
						i += 2
						break
					}
					if s[i] == '\x07' {
						i++
						break
					}
					i++
				}
			} else {
				// Other single-byte escape: \x1bA, \x1bH, \x1bM, etc.
				i++ // skip the next byte too
			}
		} else {
			buf.WriteByte(s[i])
			i++
		}
	}
	return buf.String()
}
