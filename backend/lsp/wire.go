package lsp

import (
	"encoding/json/jsontext"
	"fmt"
)

// The JSON-RPC vocabulary the editor socket and the language server share, and the
// refusal codes and sentences the browser acts on. docs/lsp-transport.md owns the rules
// these names carry.

// jsonRPCMessage is the routing view of a JSON-RPC 2.0 message. Only id, method,
// result, and error are read; others are forwarded unchanged.
type jsonRPCMessage struct {
	ID     *jsontext.Value `json:"id,omitzero"`
	Method string          `json:"method,omitempty"`
	Result jsontext.Value  `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitzero"`
}

// rpcError is a JSON-RPC error object. The code is read because one refusal is a contract the browser acts
// on, not a sentence it only shows: see serverGoneCode.
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type subscribeParams struct {
	Workspace string `json:"workspace"`
	File      string `json:"file"`
}

// cancelMethod is the JSON-RPC request-cancel notification. Its params name a request by the id the
// browser used, not the one this handler sent.
const cancelMethod = "$/cancelRequest"

// initMethod is the one request whose answer a workspace remembers: it is forwarded once, cached, and
// replayed to whoever queues behind it. The router reads it off the tracked request, because a response
// names no method.
const initMethod = "initialize"

// pendingOverflowMessage answers a request that crossed the session's bound. The bound is named because
// the editor shows the sentence to a person.
func pendingOverflowMessage(bound int) string {
	return fmt.Sprintf("too many requests waiting for the language server (%d); this one was dropped", bound)
}

// requestNotAnsweredMessage answers a forwarded request whose write or answer never happened. The cause
// goes to the log; this is the sentence a person reads.
const requestNotAnsweredMessage = "the language server did not answer this request"

// serverGoneMessage is the one sentence for the fault "this channel has no language server", whether the
// server died under a request in flight or its entry was already gone. It names no chore: the editor opens
// the file on a new server itself.
const serverGoneMessage = "the language server for this file stopped; the editor is opening it on a new one"

// serverGoneCode is the refusal code the browser acts on: it hands the channel back and asks for a new one.
// Its twin is LSP_SERVER_GONE_CODE in frontend/src/lib/utils/lsp-connection-manager.ts. The number is a
// contract between the two languages, and sits outside LSP's -320xx and -328xx ranges.
const serverGoneCode = -32999

// refusalCode is the code of every refusal the person only reads.
const refusalCode = -32000

// notReadingMessage answers a message refused by a full queue, which means the server stopped
// reading its stdin.
func notReadingMessage(bound int) string {
	return fmt.Sprintf("the language server is not reading (%d messages waiting); this one was not sent", bound)
}

// ServerMessage is one frame from a language server, stamped with the ProcessKey of the connection that
// produced it. Without the stamp a receiver can only show the frame to everyone, and a publishDiagnostics
// body quotes the source text of one workspace.
type ServerMessage struct {
	WorkspaceKey string
	Msg          jsontext.Value
}
