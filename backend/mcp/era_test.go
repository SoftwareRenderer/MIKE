package mcp

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"mike/backend/httputil"
)

// These tests see the era pin and the capability decline from the outside: a stub answers JSON-RPC by hand
// and records every method it saw. It echoes the id it was given, so the client is never left waiting.

// wireLog is what a probe server saw, request by request.
type wireLog struct {
	mu   sync.Mutex
	seen []wireRequest
}

type wireRequest struct {
	Method string
	Params map[string]any
}

func (w *wireLog) record(method string, params map[string]any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.seen = append(w.seen, wireRequest{Method: method, Params: params})
}

func (w *wireLog) byMethod(method string) []wireRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []wireRequest
	for _, r := range w.seen {
		if r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

// probeServer answers each method with what answer returns. A nil result with a non-nil error is sent as
// a JSON-RPC error, which is how a server reports an unknown method.
func probeServer(t *testing.T, answer func(method string) (map[string]any, map[string]any)) (*httptest.Server, *wireLog) {
	t.Helper()
	log := &wireLog{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req struct {
			ID     jsontext.Value `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		log.record(req.Method, req.Params)
		if len(req.ID) == 0 {
			// A notification gets the 202 an MCP server owes it, with no body.
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result, rpcErr := answer(req.Method)
		body := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		if rpcErr != nil {
			body["error"] = rpcErr
		} else {
			body["result"] = result
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, body)
	}))
	t.Cleanup(ts.Close)
	return ts, log
}

// handshakeEra answers like a server that has never heard of server/discover and negotiates
// 2025-06-18, the shape most deployed MCP servers have.
func handshakeEra(method string) (map[string]any, map[string]any) {
	if method == "server/discover" {
		return nil, map[string]any{"code": -32601, "message": "Method not found"}
	}
	if method == "initialize" {
		return map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "legacy-probe", "version": "1"},
		}, nil
	}
	return map[string]any{}, nil
}

// statelessEra answers the pinned version and asks for nothing.
func statelessEra(method string) (map[string]any, map[string]any) {
	if method == "server/discover" {
		return map[string]any{
			"protocolVersion":   Era,
			"supportedVersions": []string{Era},
			"capabilities":      map[string]any{"tools": map[string]any{}},
			"serverInfo":        map[string]any{"name": "modern-probe", "version": "1"},
		}, nil
	}
	if method == "initialize" {
		return map[string]any{
			"protocolVersion": Era,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "modern-probe", "version": "1"},
		}, nil
	}
	return map[string]any{}, nil
}

// TestHandshakeEraServerIsRefusedByName checks the refusal against the shape most servers ship. The SDK
// falls back to the initialize handshake on its own, so what is under test is MIKE's refusal afterwards.
func TestHandshakeEraServerIsRefusedByName(t *testing.T) {
	ts, log := probeServer(t, handshakeEra)

	_, err := connect(t.Context(), registered(ts.URL, 2), testID)
	if err == nil {
		t.Fatal("a handshake-era server connected")
	}
	if kind := kindOf(t, err); kind != FailureWrongEra {
		t.Errorf("kind = %q, want %q (%v)", kind, FailureWrongEra, err)
	}
	if !strings.Contains(err.Error(), Era) {
		t.Errorf("the refusal must name the version MIKE speaks: %q", err)
	}
	// The fallback happened, which is the point: nothing but MIKE's own check refused it.
	if len(log.byMethod("server/discover")) == 0 {
		t.Error("no server/discover on the wire, so the fallback was never exercised")
	}
	if len(log.byMethod("initialize")) == 0 {
		t.Error("no initialize on the wire: nothing was negotiated, so the refusal proves nothing")
	}
}

// TestClientDeclaresOnlyTheFormItAnswers reads the declared capabilities off the wire. The form
// declaration is what permits a server to ask MIKE anything at all, so dropping it would leave an
// input_required unaskable; everything else has to stay off the wire, because a server is only stopped
// from sending a request the client never declared.
func TestClientDeclaresOnlyTheFormItAnswers(t *testing.T) {
	ts, log := probeServer(t, statelessEra)
	sess, err := connect(t.Context(), registered(ts.URL, 3), testID)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer sess.close()

	discovered := log.byMethod("server/discover")
	if len(discovered) == 0 {
		t.Fatal("no server/discover on the wire to read the declaration from")
	}
	// The SEP-2575 triple travels in _meta, which is the whole shape change of the stateless era.
	meta, _ := discovered[0].Params["_meta"].(map[string]any)
	if meta == nil {
		t.Fatalf("server/discover carried no _meta: %v", discovered[0].Params)
	}
	if got, _ := meta["io.modelcontextprotocol/protocolVersion"].(string); got != Era {
		t.Errorf("declared protocol version %q, want %q", got, Era)
	}
	caps, present := meta["io.modelcontextprotocol/clientCapabilities"]
	if !present {
		t.Fatal("no clientCapabilities on the wire, so the version check could not have run")
	}
	body, _ := json.Marshal(caps)
	var declared struct {
		Elicitation struct {
			Form map[string]any `json:"form"`
			URL  map[string]any `json:"url"`
		} `json:"elicitation"`
	}
	if err := json.Unmarshal(body, &declared); err != nil {
		t.Fatalf("clientCapabilities is not the shape this package builds: %v (%s)", err, body)
	}
	if declared.Elicitation.Form == nil {
		t.Errorf("elicitation.form is undeclared, so no server may ask MIKE for anything: %s", body)
	}
	if declared.Elicitation.URL != nil {
		t.Errorf("elicitation.url is declared, which permits a third-party address in the board: %s", body)
	}
	for _, declined := range []string{"sampling", "roots"} {
		if strings.Contains(string(body), declined) {
			t.Errorf("the client declared %s, which MIKE declines: %s", declined, body)
		}
	}
	info, ok := meta["io.modelcontextprotocol/clientInfo"].(map[string]any)
	if !ok || info["name"] != testID.Name {
		t.Errorf("clientInfo = %v, want the identity MIKE was given", meta["io.modelcontextprotocol/clientInfo"])
	}
}

// A registered server is dialled with MIKE's own egress client, which is what keeps the address rule in
// force: the URL is a person's, and the address it names is still bounded.
func TestTheAddressRuleAppliesToARegisteredServer(t *testing.T) {
	for _, url := range []string{
		"http://169.254.169.254/latest/meta-data/", // the cloud metadata address
		"http://0.0.0.0:9999/mcp",
	} {
		_, err := connect(t.Context(), registered(url, 2), testID)
		if err == nil {
			t.Errorf("%s connected, so the address rule is not on this path", url)
			continue
		}
		// The refusal is the egress rule's own, not a message MIKE invented.
		if !errors.Is(err, httputil.ErrInternalAddress) {
			t.Errorf("%s: %v, want the non-public-address refusal", url, err)
		}
	}
}
