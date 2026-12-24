package exec

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"mike/backend/config"
	"mike/backend/extensions"
	"mike/backend/fsutil"
	"mike/backend/git"
	"mike/backend/mcp"
	"mike/backend/store"
	"mike/backend/stream"
	"mike/backend/types"

	"mike/pkg/bridge"
	"mike/pkg/bridge/protocol"
	"mike/pkg/logging"
	"mike/pkg/textedit"
)

// toolRunner dispatches a tool call to the handler registered under its name.
//
// It holds the dependencies its handlers use, no lock and no executionState: a tool call is
// serialized by the worktree lock runToolProtected takes, and the state a call runs against arrives
// per call in toolEnv because one executor runs many tasks. The bridge-recovery latch executeTool
// clears after a successful call is taskMu-guarded, so clearing it stays on TaskExecutor.
type toolRunner struct {
	store        *store.Store
	configStore  *config.ConfigStore
	appStreamMgr *stream.AppStreamManager
	// The LSP manager belongs to TaskExecutor, which also hands it to the turn-boundary
	// diagnostics, so the runner reads it instead of holding a copy that can fall behind.
	lspMgr func() lspManager
	// A func value: storing a task belongs to the executor, not to the dispatcher.
	storeTask func(*types.Task, string) error
	// A func value for the same reason: the naming request is the executor's to make.
	nameTask func(projectID, taskID string)
	// A func value: the executor owns the registry, so a copy here could fall behind it.
	extTools func() *extensions.ToolRegistry
	// A func value for the same reason: the tool call must see the registry the offer sees.
	mcpTools func() *mcp.Registry
	// What an MCP server asked a person for. It lives on the executor because the call that answers a
	// question may arrive on a later turn.
	serverInput *serverInputCache
	// A func value so a test here needs no network. The policy is tested in backend/extensions.
	egress egressFunc
	// One entry per name in types.CoreToolNames(); TestEveryDeclaredToolIsDispatched is what fails
	// when a name is missing from it.
	handlers map[string]toolHandler
}

// toolHandler runs one tool call in the environment its dispatch built. A handler takes from env
// only what it needs: a board tool reads env.task, a file tool resolves a reader and a writer, bash
// streams through env.output.
type toolHandler func(ctx context.Context, args map[string]any, env *toolEnv) (string, bool)

// newToolRunner builds the dispatcher once, so every executor wires its tools the same way.
func (te *TaskExecutor) newToolRunner() *toolRunner {
	r := &toolRunner{
		store:        te.store,
		configStore:  te.configStore,
		appStreamMgr: te.appStreamMgr,
		lspMgr:       func() lspManager { return te.lspMgr },
		storeTask:    te.storeTask,
		nameTask:     te.NameTaskAsync,
		extTools:     func() *extensions.ToolRegistry { return te.extTools },
		mcpTools:     func() *mcp.Registry { return te.mcpReg },
		serverInput:  &te.mcpInput,
		egress:       extensions.Egress,
	}
	r.handlers = map[string]toolHandler{
		types.ToolReadFile:      r.runReadFile,
		types.ToolWriteFile:     r.runWriteFile,
		types.ToolEditFile:      r.runEditFile,
		types.ToolBash:          r.runBash,
		types.ToolAskQuestion:   r.runAskQuestion,
		types.ToolRequestReview: r.runRequestReview,
		types.ToolCreateTask:    r.runCreateTask,
		types.ToolViewTasks:     r.runViewTasks,
		types.ToolEditTask:      r.runEditTask,
		types.ToolLSPReferences: r.runLSPReferences,
		types.ToolLSPDefinition: r.runLSPDefinition,
		types.ToolLSPHover:      r.runLSPHover,
		types.ToolLSPRename:     r.runLSPRename,
	}
	return r
}

// run dispatches one tool call and reports the question an MCP server asked, if it asked one. Sandbox
// callbacks come from state; when they are nil the task's project runs without a sandbox and the tool
// call works on the host, and a sandboxed task with no callbacks is refused instead
// (toolEnv.hostGuard). ctx cancels long-running tools (bash) when the task stops, and outputCallback,
// if non-nil, receives incremental output from the streaming tools.
func (r *toolRunner) run(ctx context.Context, name string, args map[string]any, worktreePath string, task *types.Task, state *executionState, outputCallback func(toolID string, text string)) (string, bool, *mcpAsk, *int64) {
	env := newToolEnv(state, worktreePath, task, outputCallback)
	result, success := r.dispatch(ctx, name, args, env)
	return result, success, env.mcpAsk, env.bytesWritten
}

// dispatch runs one call through the owner of its name.
func (r *toolRunner) dispatch(ctx context.Context, name string, args map[string]any, env *toolEnv) (string, bool) {
	handler, ok := r.handlers[name]
	if !ok {
		// The reserved prefix decides which owner a name belongs to, so a name that reads as MCP never
		// reaches the contributed registry.
		if strings.HasPrefix(name, types.MCPToolNamePrefix) {
			return r.runMCPTool(ctx, name, args, env)
		}
		// Not a core tool; it may be one an extension contributes.
		return r.runContributedTool(ctx, name, args, env)
	}
	return handler(ctx, args, env)
}

// unknownTool is what a call answers with when no owner claims its name.
func unknownTool(name string) string {
	// The same wording a core tool uses for an unknown name.
	return fmt.Sprintf("Unknown tool: %s", name)
}

// failed is how a tool call that did not succeed answers. The message is the whole answer: a failed
// call that returns nothing is indistinguishable from one still running.
func failed(err error) (string, bool) {
	return fmt.Sprintf("Error: %v", err), false
}

// maxToolResultBytes is what one tool result may cost the conversation: a command's output and a read's
// windowed content are both held to it, and every cut says so, because a truncated result that reads as the
// whole one sends the model off to conclude something that is not there.
const (
	maxToolResultBytes = 50 * 1024
	commandCutNotice   = "\n\n... (output truncated at 50KB) ..."
	readCutNotice      = "\n\n... (file truncated at 50KB, use offset/limit parameters to read remaining lines) ..."
)

// toolResultText repairs the foreign bytes a tool produced, once, before anything marshals them: the
// task frame, the stored tool_call row and the conversation. v2 answers an encode error beside partial
// bytes where v1 wrote U+FFFD, so one stray byte would end the turn and store a half-written row. The
// cap above cuts on a byte index and can split a rune, which is the everyday source of such a string.
func toolResultText(s string) string { return strings.ToValidUTF8(s, "\ufffd") }

// orFail answers with a handler's own result, or with its error in the failed shape.
func orFail(result string, err error) (string, bool) {
	if err != nil {
		return failed(err)
	}
	return result, true
}

// toolEnv is what one tool call runs against: the task, its worktree, its output callback, and the
// sandbox callbacks it started with. It borrows the executionState for the call and owns none of it.
//
// The snapshot is load-bearing — a recreate swaps the callbacks mid-run, and mixing the old
// container's reader with the new one's writer looks like a broken pipe and gets retried. Two reads
// go back to live state instead, reader and recoverBridge, because a retry after a recovery must not
// reuse the connection that just died.
type toolEnv struct {
	state        *executionState
	task         *types.Task
	worktreePath string
	// output receives incremental output from a streaming tool; nil when nobody is watching.
	output func(toolID string, text string)
	sb     sandboxState
	// mcpAsk is set by an MCP call the server would not run until a person answers it. The turn settles
	// it as a question, not a failure.
	mcpAsk *mcpAsk
	// bytesWritten is set only by a successful write_file call.
	bytesWritten *int64
}

// newToolEnv takes the one snapshot every callback the call then uses comes from.
func newToolEnv(state *executionState, worktreePath string, task *types.Task, output func(toolID string, text string)) *toolEnv {
	return &toolEnv{
		state:        state,
		task:         task,
		worktreePath: worktreePath,
		output:       output,
		sb:           state.sandbox(),
	}
}

// recoverBridge refreshes stale sandbox callbacks after a transport failure.
// Unknown bash outcomes are not retried.
func (e *toolEnv) recoverBridge(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, bridge.ErrOutcomeUnknown) || !bridge.IsTransportError(err) {
		return false
	}
	recover := e.state.sandbox().recoverBridge
	if recover == nil {
		return false
	}
	return recover()
}

// hostGuard is the closed door behind the host fallbacks below: what a tool call uses when the task
// has no sandbox callbacks, which means its project runs without a sandbox. A sandboxed task must
// never reach one, so a missing callback fails closed here rather than working on the host behind
// the container.
func (e *toolEnv) hostGuard(what string) error {
	if e.state.sandboxEnabled {
		return fmt.Errorf("cannot %s on the host: this task's project is sandboxed and its sandbox bridge is not connected", what)
	}
	return nil
}

func (e *toolEnv) hostRead() readFunc {
	return func(_ context.Context, p string) ([]byte, error) {
		if err := e.hostGuard("read files"); err != nil {
			return nil, err
		}
		norm := normalizePath(e.state.projectName, p)
		if !filepath.IsAbs(norm) {
			norm = filepath.Join(e.worktreePath, norm)
		}
		return readFileCapped(norm)
	}
}

func (e *toolEnv) hostWrite() writeFunc {
	if err := e.hostGuard("write files"); err != nil {
		return func(_ context.Context, p, c string) (int64, error) { return 0, err }
	}
	return func(_ context.Context, p, c string) (int64, error) {
		norm := normalizePath(e.state.projectName, p)
		if !filepath.IsAbs(norm) {
			norm = filepath.Join(e.worktreePath, norm)
		}
		if err := os.MkdirAll(filepath.Dir(norm), 0o700); err != nil {
			return 0, err
		}
		// Atomic: an interrupted write costs the temporary, never the file. Both watchers skip
		// fsutil's temporary names.
		n, err := fsutil.WriteFileAtomic(norm, []byte(c))
		return int64(n), err
	}
}

// reader answers which reader a tool call uses: the container's when the task has a bridge, the host
// fallback otherwise. It reads live state, not the snapshot, so a retry after bridge recovery does
// not reuse the reader of the connection that just died.
func (e *toolEnv) reader() readFunc {
	if r := e.state.sandbox().read; r != nil {
		return r
	}
	return e.hostRead()
}

// writer is the write callback the call was dispatched with, or the host fallback when its project
// has no sandbox. Retrying after a recovery answers through this too: the snapshot is what the call
// committed to.
func (e *toolEnv) writer() writeFunc {
	if e.sb.write != nil {
		return e.sb.write
	}
	return e.hostWrite()
}

func (r *toolRunner) runReadFile(ctx context.Context, args map[string]any, env *toolEnv) (string, bool) {
	path, _ := args["path"].(string)
	data, err := env.reader()(ctx, path)
	if err != nil {
		if env.recoverBridge(err) {
			if data, err = env.reader()(ctx, path); err != nil {
				return failed(err)
			}
		} else {
			return failed(err)
		}
	}
	content, refuse := windowLines(string(data), args)
	if refuse != "" {
		return refuse, false
	}
	// Truncate to keep a huge file out of the WebSocket frames: the LLM does not need all of it, and
	// the notice tells it more exists.
	if len(content) > maxToolResultBytes {
		content = content[:maxToolResultBytes] + readCutNotice
	}
	return content, true
}

// windowLines applies a read_file offset/limit window so the LLM can read any region of a large
// file. A non-empty second result is the message for a window the file cannot satisfy.
func windowLines(content string, args map[string]any) (string, string) {
	lines := strings.Split(content, "\n")
	offset, hasOffset := args["offset"].(float64)
	if !hasOffset || int(offset) <= 0 {
		limit, hasLimit := args["limit"].(float64)
		if !hasLimit || int(limit) <= 0 {
			return content, ""
		}
		// limit without offset: take the first N lines, silently clamping an oversized limit.
		if int(limit) < len(lines) {
			lines = lines[:int(limit)]
		}
		return strings.Join(lines, "\n"), ""
	}
	offsetIdx := int(offset) - 1 // 1-indexed to 0-indexed
	if offsetIdx >= len(lines) {
		// An offset past the end is answered explicitly so the LLM can correct its request, rather
		// than silently returning empty.
		return "", fmt.Sprintf("Error: offset %d is past the end of the file (file has %d line(s)). Use a valid offset.", int(offset), len(lines))
	}
	lines = lines[offsetIdx:]
	// A valid offset silently clamps an oversized limit to the remaining lines.
	if limit, ok := args["limit"].(float64); ok && int(limit) > 0 && int(limit) < len(lines) {
		lines = lines[:int(limit)]
	}
	return strings.Join(lines, "\n"), ""
}

func (r *toolRunner) runWriteFile(ctx context.Context, args map[string]any, env *toolEnv) (string, bool) {
	path, _ := args["path"].(string)
	content, _ := args["content"].(string)
	write := env.writer()
	n, err := write(ctx, path, content)
	if err != nil {
		if env.recoverBridge(err) {
			write = env.writer()
			n, err = write(ctx, path, content)
			if err != nil {
				return failed(err)
			}
		} else {
			return failed(err)
		}
	}
	env.bytesWritten = &n
	return fmt.Sprintf("Wrote %d bytes to %s", n, path), true
}

func (r *toolRunner) runEditFile(ctx context.Context, args map[string]any, env *toolEnv) (string, bool) {
	path, _ := args["path"].(string)
	editsRaw, ok := args["edits"].(jsontext.Value)
	if !ok {
		editsRaw, _ = json.Marshal(args["edits"])
	}
	var edits []protocol.Edit
	if err := json.Unmarshal(editsRaw, &edits); err != nil {
		return failed(fmt.Errorf("parse edits: %w", err))
	}
	if len(edits) == 0 {
		return failed(textedit.ErrNoEdits)
	}

	// A sandboxed task has the bridge hold the file, so the content stays inside the container and
	// the replacement runs under its per-file lock. The callback is nil when the task is not sandboxed.
	if edit := env.sb.edit; edit != nil {
		if err := edit(ctx, path, edits); err != nil {
			if env.recoverBridge(err) {
				if err := edit(ctx, path, edits); err != nil {
					return failed(err)
				}
			} else {
				return failed(err)
			}
		}
		return fmt.Sprintf("Edited %s (%d edit(s) applied)", path, len(edits)), true
	}

	read := env.reader()
	data, err := read(ctx, path)
	if err != nil {
		if env.recoverBridge(err) {
			read = env.reader()
			if data, err = read(ctx, path); err != nil {
				return failed(err)
			}
		} else {
			return failed(err)
		}
	}
	replacements := make([]textedit.Edit, len(edits))
	for i, e := range edits {
		replacements[i] = textedit.Edit{OldText: e.OldText, NewText: e.NewText}
	}
	result, err := textedit.Apply(string(data), replacements)
	if err != nil {
		return failed(err)
	}
	write := env.writer()
	if _, err := write(ctx, path, result); err != nil {
		if env.recoverBridge(err) {
			write = env.writer()
			if _, err := write(ctx, path, result); err != nil {
				return failed(err)
			}
		} else {
			return failed(err)
		}
	}
	return fmt.Sprintf("Edited %s (%d edit(s) applied)", path, len(edits)), true
}

func (r *toolRunner) runBash(ctx context.Context, args map[string]any, env *toolEnv) (string, bool) {
	cmd, _ := args["command"].(string)
	if strings.TrimSpace(cmd) == "" {
		// An empty command is a call that lost its argument, not a command that printed nothing.
		return failed(errors.New("command is required"))
	}
	// The tool's argument and the bridge's unit are both whole seconds; the host bash path is given a
	// time.Duration, so the two meet at its call below.
	timeoutSecs := int64(5)
	if t, ok := args["timeout"].(float64); ok {
		timeoutSecs = int64(t)
	}
	if timeoutSecs > 300 {
		timeoutSecs = 300
	}

	// The snapshot, until a recovery replaces both callbacks together.
	run := func(exec execFunc, stream execStreamFunc) (string, error) {
		// Bridge errors mean the command never reached the agent, so retrying is safe.
		if stream != nil && env.output != nil {
			return stream(ctx, cmd, timeoutSecs, func(text string) { env.output(env.task.ID, text) })
		} else if exec != nil {
			// ctx propagates task cancellation
			return exec(ctx, cmd, timeoutSecs)
		}
		if err := env.hostGuard("run commands"); err != nil {
			return "", err
		}
		// Direct execution (no sandbox), streaming output line by line. The timeout is enforced
		// there, so a command that never exits cannot pin the tool.
		var onLine func(text string)
		if env.output != nil {
			onLine = func(text string) { env.output(env.task.ID, text) }
		}
		return execCommandStream(ctx, env.worktreePath, cmd, time.Duration(timeoutSecs)*time.Second, onLine)
	}

	out, err := run(env.sb.exec, env.sb.execStream)
	// Retry only proven pre-dispatch failures; later failures have unknown outcomes.
	if err != nil && errors.Is(err, bridge.ErrNotDispatched) && !errors.Is(err, bridge.ErrOutcomeUnknown) && env.recoverBridge(err) {
		refreshed := env.state.sandbox()
		out, err = run(refreshed.exec, refreshed.execStream)
	}

	// Strip ANSI escape codes so the LLM sees clean text and the frontend displays it without
	// garbled sequences.
	out = stripANSI(out)
	// The cap lands before the reason goes in front of the output: a command that exits non-zero emits the
	// same bytes a succeeding one does.
	if len(out) > maxToolResultBytes {
		// This cut removes the capture's own marker, which held the dropped byte count,
		// so it is logged here.
		logging.For(logging.Tools).With(logging.TaskID, env.task.ID).Warnf(
			"dropped %d bytes of tool output beyond the %d byte per-result cap",
			len(out)-maxToolResultBytes, maxToolResultBytes)
		out = out[:maxToolResultBytes] + commandCutNotice
	}
	if err != nil {
		return fmt.Sprintf("Failed: %v\n%s", err, out), false
	}
	return out, true
}

func (r *toolRunner) runAskQuestion(_ context.Context, args map[string]any, _ *toolEnv) (string, bool) {
	question, _ := args["question"].(string)
	if question == "" {
		return failed(errors.New("question is required"))
	}
	return question, true
}

// runRequestReview accepts a completed-work request only when the model says what to review: the card
// body, the commit message and the merge-conflict prompt all read that one argument.
func (r *toolRunner) runRequestReview(_ context.Context, args map[string]any, env *toolEnv) (string, bool) {
	if strings.TrimSpace(argStr(args, "summary")) == "" {
		return failed(errors.New("summary is required"))
	}
	if env.task.IsPlanMode() {
		createdIDs := r.planCreatedTaskIDs(env.task, env.state)
		if len(createdIDs) == 0 {
			return "Error: Cannot complete planning without creating tasks. Use create_task() to add at least one task first.", false
		}
		independentCount := 0
		nestedCount := 0
		for _, id := range createdIDs {
			t, err := r.store.TaskByID(id)
			if err != nil {
				continue
			}
			if t.ParentTaskID == "" {
				independentCount++
			} else {
				nestedCount++
			}
		}
		var summary string
		if independentCount > 0 && nestedCount > 0 {
			summary = fmt.Sprintf("Plan created with %d task%s and %d subtask%s. Awaiting approval.",
				independentCount, git.PluralS(independentCount), nestedCount, git.PluralS(nestedCount))
		} else if independentCount > 0 {
			summary = fmt.Sprintf("Plan created with %d task%s. Awaiting approval.",
				independentCount, git.PluralS(independentCount))
		} else {
			summary = fmt.Sprintf("Plan created with %d subtask%s. Awaiting approval.",
				nestedCount, git.PluralS(nestedCount))
		}
		logging.For(logging.Tools).Infof("plan mode: %s", summary)
	}
	return "Task complete", true
}

func (r *toolRunner) runCreateTask(_ context.Context, args map[string]any, env *toolEnv) (string, bool) {
	return orFail(r.handleCreateTask(args, env.task, env.state))
}

func (r *toolRunner) runViewTasks(_ context.Context, _ map[string]any, env *toolEnv) (string, bool) {
	return orFail(r.handleViewTasks(env.task))
}

func (r *toolRunner) runEditTask(_ context.Context, args map[string]any, env *toolEnv) (string, bool) {
	return orFail(r.handleEditTask(args, env.task))
}

func (r *toolRunner) runLSPReferences(ctx context.Context, args map[string]any, env *toolEnv) (string, bool) {
	return orFail(r.handleLSPSymbolRequest(ctx, args, env.worktreePath, "textDocument/references", map[string]any{"includeDeclaration": true}, env.reader()))
}

func (r *toolRunner) runLSPDefinition(ctx context.Context, args map[string]any, env *toolEnv) (string, bool) {
	return orFail(r.handleLSPSymbolRequest(ctx, args, env.worktreePath, "textDocument/definition", nil, env.reader()))
}

func (r *toolRunner) runLSPHover(ctx context.Context, args map[string]any, env *toolEnv) (string, bool) {
	return orFail(r.handleLSPSymbolRequest(ctx, args, env.worktreePath, "textDocument/hover", nil, env.reader()))
}

// runLSPRename writes through the same callbacks write_file uses, so a rename lands as one
// checkpoint's worth of changes in the task diff.
func (r *toolRunner) runLSPRename(ctx context.Context, args map[string]any, env *toolEnv) (string, bool) {
	return orFail(r.handleLSPRename(ctx, args, env.worktreePath, env.reader(), env.writer()))
}

// toolResult holds one executed tool call's outcome. Incomplete calls (empty ID/name) are skipped during
// execution, so toolResults is not index-aligned with lc.pendingToolCalls.
type toolResult struct {
	toolCallID   string
	output       string
	messageID    string         // persisted tool_call message ID
	args         map[string]any // parsed tool args
	rawArgs      string         // raw tool args JSON
	success      bool
	duration     int64
	bytesWritten *int64
	// mcpAsk is set when an MCP server would not run the call until a person answers it. The turn
	// settles it as a question; answering it completes the call instead of ending the turn.
	mcpAsk *mcpAsk
}
