package exec

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"mike/backend/mcp"
	"mike/pkg/logging"
)

// A tool from a registered MCP server. Like a contributed tool it runs in this process, so a project's
// Network Isolation says nothing about it; tool_extension.go and the Sandbox Configuration own that
// sentence.
//
// The registry answers which server runs a name, and it is the answer the offer gave: a name the offer
// withheld is an unknown tool here too, never a call.

// maxInputRounds is how often one call may be sent back for more information. Asking again when a
// reply misses something is expected behaviour; a call that never stops asking is refused here.
const maxInputRounds = 3

// inputEntriesPerTask bounds what one task may leave held. inputEntryAge bounds how long a held
// question is worth answering: past it the server is asked again.
const (
	inputEntriesPerTask = 8
	inputEntryAge       = 15 * time.Minute
)

// mcpAsk is a call the server sent back for information before it would run. The turn settles it as a
// question; the same call, answered, completes it. pending always holds at least one request — the
// shape with none is reported in holdMCPCall and never reaches this type.
type mcpAsk struct {
	tool    mcp.OfferedTool
	args    map[string]any
	pending *mcp.PendingInput
}

// heldAsk is one outstanding question, and how many times its call has already been answered back.
type heldAsk struct {
	pending *mcp.PendingInput
	rounds  int
	at      time.Time
}

// serverInputCache holds what a server asked a person for, between the turn that asked and the call
// that answers. It is memory only: a run that ended before the answer came back loses the entry, and
// the server is simply asked again. Entries are swept as they are written, so a task deleted while it
// waited leaves nothing behind.
type serverInputCache struct {
	mu     sync.Mutex
	byTask map[string]map[string]heldAsk
}

func (c *serverInputCache) put(taskID, key string, ask heldAsk) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byTask == nil {
		c.byTask = map[string]map[string]heldAsk{}
	}
	held := c.byTask[taskID]
	if held == nil {
		held = map[string]heldAsk{}
		c.byTask[taskID] = held
	}
	for existing, entry := range held {
		if time.Since(entry.at) > inputEntryAge {
			delete(held, existing)
		}
	}
	for len(held) >= inputEntriesPerTask {
		oldest, oldestAt := "", time.Time{}
		for existing, entry := range held {
			if oldest == "" || entry.at.Before(oldestAt) {
				oldest, oldestAt = existing, entry.at
			}
		}
		delete(held, oldest)
	}
	ask.at = time.Now()
	held[key] = ask
}

func (c *serverInputCache) peek(taskID, key string) (heldAsk, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.byTask[taskID][key]
	if !ok || time.Since(entry.at) > inputEntryAge {
		return heldAsk{}, false
	}
	return entry, true
}

func (c *serverInputCache) drop(taskID, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.byTask[taskID], key)
}

func (r *toolRunner) runMCPTool(ctx context.Context, name string, args map[string]any, env *toolEnv) (string, bool) {
	var reg *mcp.Registry
	if r.mcpTools != nil {
		reg = r.mcpTools()
	}
	if reg == nil {
		return unknownTool(name), false
	}
	offered, ok := reg.Lookup(ctx, env.task.ProjectID, name)
	if !ok {
		return unknownTool(name), false
	}

	// Only a call carrying the answer argument can complete a held question. An answer that arrives
	// after its entry aged out runs as a new call, and the server asks again.
	key := inputKey(offered, args)
	if replies, answering := serverAnswers(args); answering {
		if held, heldOK := r.serverInput.peek(env.task.ID, key); heldOK {
			if action := refusalOf(held.pending, replies); action != "" {
				return r.declineMCPCall(ctx, reg, name, env, offered, args, key, held, action)
			}
			return r.answerMCPCall(ctx, reg, name, env, offered, args, key, held, replies)
		}
	}

	result, err := reg.Call(ctx, offered, args)
	if err != nil {
		return r.reportMCPFailure(ctx, name, env, offered, err)
	}
	if result.Pending != nil {
		return r.holdMCPCall(env, name, offered, args, key, result.Pending, 0)
	}
	logMCPCall(name, env, offered, len(result.Text))
	return result.Text, true
}

// answerMCPCall runs a held call again with the person's reply under the request keys the server used,
// and its state echoed back unchanged.
func (r *toolRunner) answerMCPCall(ctx context.Context, reg *mcp.Registry, name string, env *toolEnv,
	offered mcp.OfferedTool, args map[string]any, key string, held heldAsk, answers map[string]map[string]any) (string, bool) {
	if !held.pending.Accepts(answers) {
		// The gap is named here rather than sent: the server would only ask for the same field again.
		return fmt.Sprintf("That answer does not cover what mcp-server=%s asked for. Call %s again with %s holding one reply per request, each holding the fields it named.",
			offered.Server.Name, name, mcp.InputArg), false
	}
	result, err := reg.Answer(ctx, offered, args, held.pending, answers)
	if err != nil {
		return r.reportMCPFailure(ctx, name, env, offered, err)
	}
	if result.Pending != nil {
		if held.rounds+1 >= maxInputRounds {
			r.serverInput.drop(env.task.ID, key)
			return fmt.Sprintf("mcp-server=%s asked for more information %d times on one call; it stopped there",
				offered.Server.Name, held.rounds+1), false
		}
		return r.holdMCPCall(env, name, offered, args, key, result.Pending, held.rounds+1)
	}
	r.serverInput.drop(env.task.ID, key)
	logMCPCall(name, env, offered, len(result.Text))
	return result.Text, true
}

// declineMCPCall sends the operator's refusal to the server. Elicitation answers accept, decline or
// cancel, so a refusal is an answer the server is owed: unspoken, the call waits for a reply that will
// never come.
func (r *toolRunner) declineMCPCall(ctx context.Context, reg *mcp.Registry, name string, env *toolEnv,
	offered mcp.OfferedTool, args map[string]any, key string, held heldAsk, action string) (string, bool) {
	r.serverInput.drop(env.task.ID, key)
	refuse := reg.Decline
	if action == actionCancel {
		refuse = reg.Cancel
	}
	result, err := refuse(ctx, offered, args, held.pending)
	// said is what the server answered the refusal with. A tool that reports its own failure is
	// answering the refusal — "nothing was deployed" is its answer, not a fault of the connection.
	var said string
	if err != nil {
		var fault *mcp.Error
		if !errors.As(err, &fault) || fault.Kind != mcp.FailureToolError {
			return r.reportMCPFailure(ctx, name, env, offered, err)
		}
		if fault.Cause != nil {
			said = fault.Cause.Error()
		}
	} else if result.Pending != nil {
		// Asking again after a refusal is not an answer to it.
		return fmt.Sprintf("mcp-server=%s was told the operator refused, and asked for more information anyway; the call stopped there",
			offered.Server.Name), false
	} else {
		said = result.Text
	}
	refused := "declined to give"
	if action == actionCancel {
		refused = "cancelled the request for"
	}
	answer := fmt.Sprintf("mcp-server=%s was told the operator %s what %s asked for, and the tool did not run.",
		offered.Server.Name, refused, name)
	if said != "" {
		answer += " The server said: " + said
	}
	logMCPCall(name, env, offered, len(answer))
	return answer, true
}

// holdMCPCall records the server's question against this exact call and answers the turn with it. The
// turn then answers it from the parent's context or puts it in front of the person.
func (r *toolRunner) holdMCPCall(env *toolEnv, name string, offered mcp.OfferedTool, args map[string]any,
	key string, pending *mcp.PendingInput, rounds int) (string, bool) {
	if len(pending.Requests) == 0 {
		// The load-shedding shape: call again, without saying what it needs. One attempt is the rule,
		// and MIKE cannot know this tool is safe to run twice.
		return fmt.Sprintf("mcp-server=%s asked to be called again without saying what it needs; MIKE does not run a tool twice",
			offered.Server.Name), false
	}
	question := askedForInput(name, offered.Server.Name, pending)
	env.mcpAsk = &mcpAsk{tool: offered, args: args, pending: pending}
	r.serverInput.put(env.task.ID, key, heldAsk{pending: pending, rounds: rounds})
	return question, false
}

// completeMCPAsk runs a held call again with what the parent's context answered. It reports false when
// the reply does not cover what the server asked for: that question belongs to a person, not to a
// guess, and the turn stops and asks one.
func (te *TaskExecutor) completeMCPAsk(setup *taskExecSetup, tr toolResult, answer string) (string, bool) {
	if te.mcpReg == nil {
		return "", false
	}
	answers, ok := inputContent(tr.mcpAsk.pending, answer)
	if !ok || !tr.mcpAsk.pending.Accepts(answers) {
		return "", false
	}
	result, err := te.mcpReg.Answer(setup.ctx, tr.mcpAsk.tool, tr.mcpAsk.args, tr.mcpAsk.pending, answers)
	if err != nil || result.Pending != nil {
		return "", false
	}
	te.mcpInput.drop(setup.task.ID, inputKey(tr.mcpAsk.tool, tr.mcpAsk.args))
	return result.Text, true
}

// inputContent turns one answer sentence into the replies the server asked for. Text already shaped as
// the schemas describe is used as it stands. A sentence answers a request that asked for one field.
// Anything else goes unanswered rather than invented.
func inputContent(pending *mcp.PendingInput, answer string) (map[string]map[string]any, bool) {
	if len(pending.Requests) == 0 {
		return nil, false
	}
	var shaped map[string]map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(answer)), &shaped) == nil && len(shaped) > 0 {
		return shaped, true
	}
	replies := make(map[string]map[string]any, len(pending.Requests))
	for _, request := range pending.Requests {
		field, one := onlyProperty(request.Schema)
		if !one {
			return nil, false
		}
		replies[request.Key] = map[string]any{field: answer}
	}
	return replies, true
}

// onlyProperty is the single field a schema asks for, which is the one shape a sentence can answer.
func onlyProperty(schema map[string]any) (string, bool) {
	properties, ok := schema["properties"].(map[string]any)
	if !ok || len(properties) != 1 {
		return "", false
	}
	for name := range properties {
		return name, true
	}
	return "", false
}

// reportMCPFailure is the one place an MCP call's fault is turned into an answer and a log line.
func (r *toolRunner) reportMCPFailure(ctx context.Context, name string, env *toolEnv, offered mcp.OfferedTool, err error) (string, bool) {
	if ctx.Err() != nil {
		// The turn was cancelled; the loop reports that in its own words.
		return failed(err)
	}
	logging.For(logging.Tools).With(logging.TaskID, env.task.ID).Warnf(
		"%s via mcp-server=%s failed: %v", name, offered.Server.Name, err)
	return failed(err)
}

func logMCPCall(name string, env *toolEnv, offered mcp.OfferedTool, bytes int) {
	logging.For(logging.Tools).With(logging.TaskID, env.task.ID).Infof(
		"%s via mcp-server=%s ok bytes=%d", name, offered.Server.Name, bytes)
}

// askedForInput is the server's question in the server's own words. It names the server: elicitation
// requires a person to see who is asking before deciding what to hand over.
func askedForInput(name, server string, pending *mcp.PendingInput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The MCP server %s will not run %s until it is given:\n", server, name)
	for _, request := range pending.Requests {
		b.WriteString("- ")
		b.WriteString(request.Key)
		if request.Message != "" {
			fmt.Fprintf(&b, ": %s", request.Message)
		}
		if schema, err := json.Marshal(request.Schema); err == nil && string(schema) != "{}" {
			fmt.Fprintf(&b, " (expected %s)", schema)
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "Ask the operator, then call %s again with the same arguments and %s holding one reply per request. "+
		"If the operator refuses, call it again the same way with each reply holding \"action\": \"decline\" — "+
		"the call is then refused and the tool does not run.", name, mcp.InputArg)
	return strings.TrimRight(b.String(), "\n")
}

// serverAnswers is the answer argument as the wire wants it: one reply object per request key. Anything
// shaped otherwise is no answer, and the call runs as a new one.
func serverAnswers(args map[string]any) (map[string]map[string]any, bool) {
	raw, ok := args[mcp.InputArg]
	if !ok {
		return nil, false
	}
	outer, ok := raw.(map[string]any)
	if !ok || len(outer) == 0 {
		return nil, false
	}
	answers := make(map[string]map[string]any, len(outer))
	for key, value := range outer {
		reply, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		answers[key] = replyContent(reply)
	}
	return answers, true
}

// replyContent unwraps the reply shape the wire uses, which a model copies when it writes
// {"action":"accept","content":{…}}. A reply holding anything besides an action and a content holds
// fields the server's schema named, and is kept whole — as is a refusal, so refusalOf can still see it.
func replyContent(reply map[string]any) map[string]any {
	inner, hasContent := reply["content"].(map[string]any)
	if !hasContent {
		return reply
	}
	for key := range reply {
		if key != "content" && key != "action" {
			return reply
		}
	}
	if action, _ := reply["action"].(string); action == actionDecline || action == actionCancel {
		return reply
	}
	return inner
}

// The two elicitation actions that are not accepting. MIKE sends accept itself, so these are only ever
// what the operator chose.
const (
	actionDecline = "decline"
	actionCancel  = "cancel"
)

// refusalOf is the action the operator chose for this call, or the empty string when they answered it.
// A request whose own schema declares an action field is answered with that field: the server's schema
// outranks MIKE's spelling.
func refusalOf(pending *mcp.PendingInput, replies map[string]map[string]any) string {
	for _, request := range pending.Requests {
		reply, ok := replies[request.Key]
		if !ok {
			continue
		}
		action, _ := reply["action"].(string)
		if action != actionDecline && action != actionCancel {
			continue
		}
		properties, _ := request.Schema["properties"].(map[string]any)
		if _, declared := properties["action"]; declared {
			continue
		}
		return action
	}
	return ""
}

// inputKey identifies the call a held question belongs to: the server, its tool, and the arguments it
// was sent. MIKE's answer argument is excluded — it is what arrives afterwards.
func inputKey(offered mcp.OfferedTool, args map[string]any) string {
	sent := make(map[string]any, len(args))
	for key, value := range args {
		if key != mcp.InputArg {
			sent[key] = value
		}
	}
	raw, err := json.Marshal(sent)
	if err != nil {
		raw = []byte(fmt.Sprintf("%v", sent))
	}
	digest := sha256.Sum256(raw)
	return fmt.Sprintf("%s\x00%s\x00%x", offered.Server.ID, offered.Tool, digest)
}
