package mcp

// What the server asks back for mid-call: an answer is retried under the key it named, a refusal is
// answered for every outstanding request, and an ask MIKE cannot answer is refused by name.
import (
	"context"
	"encoding/json/v2"
	"strings"
	"testing"

	"mike/backend/toolresult"
)

// The era forbids a server requesting human input while it serves a tools/call, so a turn is never
// parked. The asserted fragment is the SDK's rule, not MIKE's: if an SDK upgrade makes this red, the
// handler question (docs/mcp.md) reopens.
func TestCallElicitationCannotInterruptAToolCall(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, Elicit: "target"})
	sess := dial(t, registered(fake.URL, 5))

	_, err := sess.call(t.Context(), "elicit_me", nil, nil, "")
	if err == nil {
		t.Fatal("the server elicited mid-call; the pinned era forbids it")
	}
	if kind := kindOf(t, err); kind != FailureToolError {
		t.Errorf("kind = %q, want the server's own tool failure: the refusal is the server's to report", kind)
	}
	if !strings.Contains(err.Error(), "cannot be sent while serving a request") {
		t.Errorf("the era's own refusal is missing from %q", err)
	}
}

// The era's sanctioned way for a server to need a person is an input_required on the call itself. It
// arrives as a question MIKE holds rather than a fault, and the tool has run once: a retried tool is a
// tool run twice.
func TestCallReturnsWhatTheServerNeedsInsteadOfAnAnswer(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: &inputShape{Field: "target", State: "opaque-state"}})
	sess := dial(t, registered(fake.URL, 5))

	result, err := sess.call(t.Context(), "needs_input", nil, nil, "")
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if result.Pending == nil {
		t.Fatalf("answer %q, want the server's request for input", result.Text)
	}
	if len(result.Pending.Requests) != 1 {
		t.Fatalf("requests = %+v, want the one the server asked for", result.Pending.Requests)
	}
	asked := result.Pending.Requests[0]
	if asked.Key != "target" || asked.Message != "which target?" {
		t.Errorf("asked = %+v, want the server's own key and message", asked)
	}
	if asked.Schema["type"] != "object" {
		t.Errorf("schema = %v, want the server's requestedSchema to travel", asked.Schema)
	}
	if result.Pending.State != "opaque-state" {
		t.Errorf("state = %q, want the server's own string kept", result.Pending.State)
	}
	if fake.Runs() != 1 {
		t.Errorf("the tool ran %d times, want once: nobody had answered yet", fake.Runs())
	}
}

// The retry is a new request: the server's answer arrives under its own key, and the state it sent
// comes back as the bytes it sent, because a client may not inspect or alter it.
func TestAnswerRetriesWithTheAnswerUnderTheServersOwnKey(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: &inputShape{Field: "target", State: "opaque-state"}})
	reg := registryOver(t, fake)
	name := offeredName("Fake", "needs_input")
	offered, ok := reg.Lookup(t.Context(), "p-on", name)
	if !ok {
		t.Fatalf("Lookup(%q) found nothing, so dispatch would not reach the tool the offer named", name)
	}
	ctx := t.Context()

	first, err := reg.Call(ctx, offered, nil)
	if err != nil || first.Pending == nil {
		t.Fatalf("call: result %+v err %v, want a request for input", first, err)
	}
	second, err := reg.Answer(ctx, offered, nil, first.Pending,
		map[string]map[string]any{"target": {"target": "prod"}})
	if err != nil {
		t.Fatalf("answer: %v", err)
	}
	if second.Text != "answered" {
		t.Errorf("answer = %q, want the tool's own answer once it had what it needed", second.Text)
	}
	got := fake.retry.snapshot()
	if got.ran != 1 {
		t.Fatalf("the tool saw %d retries, want one", got.ran)
	}
	if got.state != "opaque-state" {
		t.Errorf("the server received state %q, want the bytes it sent back", got.state)
	}
	body, _ := json.Marshal(got.responses)
	if !strings.Contains(string(body), "accept") || !strings.Contains(string(body), "prod") {
		t.Errorf("the server received %s, want the accepted answer under its own key", body)
	}
	if fake.Runs() != 2 {
		t.Errorf("the tool ran %d times, want once asked and once answered", fake.Runs())
	}
}

// A refusal is an answer the server is owed, and a dismissal is a different answer from a refusal: the
// action it hears is the one the person chose, and the call ends rather than waiting for someone who
// will not come.
func TestRefusalAnswersEveryRequestWithTheChosenAction(t *testing.T) {
	for _, refusal := range []struct {
		name   string
		action string
		call   func(*Registry, context.Context, OfferedTool, map[string]any, *PendingInput) (*CallResult, error)
	}{
		{"decline", actionDecline, (*Registry).Decline},
		{"cancel", actionCancel, (*Registry).Cancel},
	} {
		t.Run(refusal.name, func(t *testing.T) {
			fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: &inputShape{Field: "target", State: "opaque-state"}})
			reg := registryOver(t, fake)
			offered, ok := reg.Lookup(t.Context(), "p-on", offeredName("Fake", "needs_input"))
			if !ok {
				t.Fatalf("the tool MIKE offered is not the one it dispatches")
			}
			ctx := t.Context()

			first, err := reg.Call(ctx, offered, nil)
			if err != nil || first.Pending == nil {
				t.Fatalf("call: result %+v err %v, want a request for input", first, err)
			}
			if _, err := refusal.call(reg, ctx, offered, nil, first.Pending); err != nil {
				t.Fatalf("%s: %v", refusal.name, err)
			}
			got := fake.retry.snapshot()
			if got.ran != 1 {
				t.Fatalf("the tool saw %d retries, want one", got.ran)
			}
			if got.state != "opaque-state" {
				t.Errorf("the server received state %q, want the bytes it sent back", got.state)
			}
			body, _ := json.Marshal(got.responses)
			if !strings.Contains(string(body), refusal.action) ||
				strings.Contains(string(body), actionAccept) {
				t.Errorf("the server received %s, want the %s and no accepted answer", body, refusal.name)
			}
		})
	}
}

// MIKE's answer argument is MIKE's: the server is dialled with only the arguments it listed a schema
// for, so a server that declared additionalProperties: false is served without being contradicted.
func TestTheServerNeverSeesMIKEsOwnArgument(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: &inputShape{Field: "target", State: "opaque-state"}})
	reg := registryOver(t, fake)
	offered, ok := reg.Lookup(t.Context(), "p-on", offeredName("Fake", "needs_input"))
	if !ok {
		t.Fatal("the tool MIKE offered is not the one it dispatches")
	}
	ctx := t.Context()
	args := map[string]any{"path": "a/b", InputArg: map[string]any{"target": map[string]any{"target": "prod"}}}

	first, err := reg.Call(ctx, offered, args)
	if err != nil || first.Pending == nil {
		t.Fatalf("call: result %+v err %v, want a request for input", first, err)
	}
	if _, err := reg.Answer(ctx, offered, args, first.Pending,
		map[string]map[string]any{"target": {"target": "prod"}}); err != nil {
		t.Fatalf("answer: %v", err)
	}

	got := fake.retry.snapshot()
	if _, reached := got.args[InputArg]; reached {
		t.Errorf("the server was dialled with MIKE's own argument: %v", got.args)
	}
	if got.args["path"] != "a/b" {
		t.Errorf("the server was dialled with %v, want the arguments the model sent", got.args)
	}
	if _, kept := args[InputArg]; !kept {
		t.Errorf("the caller's arguments were rewritten, so the pending call lost its key: %v", args)
	}
}

// MIKE declares form elicitation and answers nothing else, so a server asking for another kind of
// input is refused by name. An undeclared request that arrived anyway is the server's error, and the
// sentence must say so rather than blaming the URL.
func TestAskMIKECannotAnswerIsRefusedByName(t *testing.T) {
	for _, test := range []struct {
		name  string
		want  string
		shape *inputShape
	}{
		{name: "out-of-band URL", want: "out-of-band URL", shape: &inputShape{Field: "target", Mode: "url", State: "s"}},
		{name: "roots", want: "roots request", shape: &inputShape{Roots: true, State: "s"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: test.shape})
			sess := dial(t, registered(fake.URL, 5))

			_, err := sess.call(t.Context(), "needs_input", nil, nil, "")
			if err == nil {
				t.Fatal("the server asked for input MIKE does not answer, and MIKE accepted it")
			}
			if kind := kindOf(t, err); kind != FailureUnsupportedAsk {
				t.Errorf("kind = %q, want %q", kind, FailureUnsupportedAsk)
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Errorf("the refusal does not name what was asked for (%q)", err)
			}
		})
	}
}

// An input_required that asked for nothing is the server asking to be retried. MIKE reports it instead:
// one attempt is the rule, and a tool the server never described cannot be known safe to run twice.
func TestCallThatAskedForNothingIsNotRetried(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, Input: &inputShape{State: "busy"}})
	sess := dial(t, registered(fake.URL, 5))

	result, err := sess.call(t.Context(), "needs_input", nil, nil, "")
	if err != nil {
		t.Fatalf("call: %v", err)
	}
	if result.Pending == nil {
		t.Fatalf("answer %q, want the load-shedding shape reported, not swallowed", result.Text)
	}
	if len(result.Pending.Requests) != 0 {
		t.Errorf("requests = %+v, want none", result.Pending.Requests)
	}
	if fake.Runs() != 1 {
		t.Errorf("the tool ran %d times, want once — MIKE does not retry a tool it was not told to", fake.Runs())
	}
}

// registryOver is the offer and the dispatch over one running fake, for the tests that need the API
// a turn uses rather than a session.
func registryOver(t *testing.T, fake *fakeServer) *Registry {
	t.Helper()
	return registryAt(fake.URL)
}

// The answer is bounded where it is captured, not where it is shown.
func TestCallAnswerIsCapped(t *testing.T) {
	fake := fakeMCPServer(t, fakeOptions{Stateless: true, BigText: 4 << 20})
	sess := dial(t, registered(fake.URL, 10))

	result, err := sess.call(t.Context(), "big", nil, nil, "")
	if err != nil {
		t.Fatalf("call big: %v", err)
	}
	answer := result.Text
	if len(answer) > toolresult.MaxCaptureBytes+4096 {
		t.Errorf("answer is %d bytes, want it capped near %d", len(answer), toolresult.MaxCaptureBytes)
	}
	if !strings.Contains(answer, "truncated") {
		t.Errorf("a capped answer must say so: %q…", answer[:min(len(answer), 80)])
	}
}
