package lsp

// A language server that asks something of its client waits for the answer, and MIKE serves none of
// those asks. Refusing them silently is what stops gopls reporting its load as `$/progress`, so the
// frames it can answer are answered, and nothing else may be mistaken for one.

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
)

func TestServerRequestReply(t *testing.T) {
	tests := []struct {
		name string
		msg  string
		want bool
	}{
		{"progress create is answered", `{"jsonrpc":"2.0","id":7,"method":"window/workDoneProgress/create","params":{"token":"1"}}`, true},
		{"capability registration is answered", `{"jsonrpc":"2.0","id":"a","method":"client/registerCapability"}`, true},
		{"capability unregistration is answered", `{"jsonrpc":"2.0","id":3,"method":"client/unregisterCapability"}`, true},
		// A request MIKE has no business serving stays dropped as it was, rather than getting a
		// success it did not earn.
		{"an ask MIKE does not serve is left alone", `{"jsonrpc":"2.0","id":4,"method":"window/showMessageRequest"}`, false},
		{"an answer is not a request", `{"jsonrpc":"2.0","id":7,"result":{"contents":{}}}`, false},
		{"an error answer is not a request", `{"jsonrpc":"2.0","id":7,"error":{"code":-32800,"message":"cancelled"}}`, false},
		{"a notification is not a request", `{"jsonrpc":"2.0","method":"textDocument/publishDiagnostics"}`, false},
		{"malformed is not a request", `{`, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			reply, ok := serverRequestReply(jsontext.Value(tc.msg))
			if ok != tc.want {
				t.Fatalf("answered = %v, want %v", ok, tc.want)
			}
			if !ok {
				if reply != nil {
					t.Errorf("reply = %s for a frame that is not a request to answer", reply)
				}
				return
			}
			var frame struct {
				JSONRPC string         `json:"jsonrpc"`
				ID      jsontext.Value `json:"id"`
				Result  jsontext.Value `json:"result"`
			}
			if err := json.Unmarshal(reply, &frame); err != nil {
				t.Fatalf("reply is not JSON: %v", err)
			}
			if frame.JSONRPC != "2.0" {
				t.Errorf("jsonrpc = %q, want 2.0", frame.JSONRPC)
			}
			// The id goes back as the server wrote it: a number stays a number, a string stays a string.
			var original struct {
				ID jsontext.Value `json:"id"`
			}
			if err := json.Unmarshal(jsontext.Value(tc.msg), &original); err != nil || string(original.ID) != string(frame.ID) {
				t.Errorf("id = %s, want it back as it arrived", frame.ID)
			}
			if string(frame.Result) != "null" {
				t.Errorf("result = %q, want the JSON null", string(frame.Result))
			}
		})
	}
}
