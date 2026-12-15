package protocol

import (
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
)

// Method identifiers are permanent: a retired ID stays reserved, so a stale bridge that still
// speaks the older protocol answers "unknown method" where it would otherwise reach an unrelated
// handler. IDs 0x05-0x08 are the retired shell methods (a terminal is a host-side PTY, in
// backend/sandbox and backend/term) and 0x0B is the retired write_bytes, which no host path
// sends. A changed parameter list needs a new ID: a guest that does not know a field answers
// success anyway.
const (
	MethodRead       uint8 = 0x01
	MethodWrite      uint8 = 0x02
	MethodEdit       uint8 = 0x03
	MethodBash       uint8 = 0x04
	MethodBashCancel uint8 = 0x09
	MethodLSP        uint8 = 0x0A
)

func methodString(m uint8) string {
	switch m {
	case MethodRead:
		return "read"
	case MethodWrite:
		return "write"
	case MethodEdit:
		return "edit"
	case MethodBash:
		return "bash"
	case MethodBashCancel:
		return "bash_cancel"
	case MethodLSP:
		return "lsp"
	default:
		return fmt.Sprintf("unknown(%d)", m)
	}
}

// Request is the parsed form of a request frame.
type Request struct {
	MsgID  uint32
	Method uint8
	Params []byte // raw JSON payload
}

// ParseRequest parses a request frame into a Request.
func ParseRequest(frame *Frame) (*Request, error) {
	if len(frame.Payload) < 6 {
		return nil, fmt.Errorf("request payload too short (%d bytes)", len(frame.Payload))
	}
	method := frame.Payload[0]
	// Byte 1 of the payload is reserved and carries 0.
	jsonLen := binary.BigEndian.Uint32(frame.Payload[2:6])
	if uint32(len(frame.Payload)) < 6+jsonLen {
		return nil, fmt.Errorf("request payload truncated: need %d JSON bytes, have %d", jsonLen, len(frame.Payload)-6)
	}
	params := frame.Payload[6 : 6+jsonLen]

	// A binary method carries parameters that are not JSON, so ParseRequest validates only the
	// other methods.
	if jsonLen > 0 && !isBinaryMethod(method) {
		var js jsontext.Value
		if err := json.Unmarshal(params, &js); err != nil {
			return nil, fmt.Errorf("invalid JSON params: %w", err)
		}
	}

	return &Request{
		MsgID:  frame.MsgID,
		Method: method,
		Params: params,
	}, nil
}

func isBinaryMethod(m uint8) bool {
	switch m {
	case MethodBashCancel:
		return true
	}
	return false
}

// NewRequest returns a request frame for method carrying paramsJSON.
func NewRequest(msgID uint32, method uint8, paramsJSON []byte) *Frame {
	// [method:1][reserved:1][jsonLen:4][json:params]
	payload := make([]byte, 2+4+len(paramsJSON))
	payload[0] = method
	payload[1] = 0 // reserved
	binary.BigEndian.PutUint32(payload[2:6], uint32(len(paramsJSON)))
	copy(payload[6:], paramsJSON)

	return &Frame{MsgID: msgID, Type: TypeRequest, Payload: payload}
}

// MethodString returns the name of the method.
func (r *Request) MethodString() string {
	return methodString(r.Method)
}

// Binary, non-JSON request parameters.

// newBinaryRequest builds a request frame carrying one uint32 parameter.
// Payload layout: [method:1][reserved:1][jsonLen:4=4][value:4]
func newBinaryRequest(msgID uint32, method uint8, value uint32) *Frame {
	payload := make([]byte, 2+4+4) // method + reserved + jsonLen + value
	payload[0] = method
	binary.BigEndian.PutUint32(payload[2:6], uint32(4))
	binary.BigEndian.PutUint32(payload[6:10], value)

	return &Frame{MsgID: msgID, Type: TypeRequest, Payload: payload}
}

// BashCancelParams carries the target message ID of a bash cancel request.
type BashCancelParams struct {
	TargetMsgID uint32 // MsgID of the bash request to cancel
}

// ParseBashCancelParams parses the bash_cancel parameters of a request frame.
// Format: [targetMsgID:4]
func ParseBashCancelParams(frame *Frame) (BashCancelParams, error) {
	payload := frame.Payload
	if len(payload) < 10 {
		return BashCancelParams{}, errors.New("bash_cancel payload too short")
	}
	method := payload[0]
	if method != MethodBashCancel {
		return BashCancelParams{}, fmt.Errorf("expected bash_cancel method, got %s", methodString(method))
	}
	data := payload[6:]
	if len(data) < 4 {
		return BashCancelParams{}, fmt.Errorf("bash_cancel data too short (%d bytes)", len(data))
	}
	return BashCancelParams{TargetMsgID: binary.BigEndian.Uint32(data[0:4])}, nil
}

// NewBashCancelRequest returns a bash_cancel frame asking the guest to kill the bash command
// whose request carried targetMsgID.
func NewBashCancelRequest(msgID uint32, targetMsgID uint32) *Frame {
	return newBinaryRequest(msgID, MethodBashCancel, targetMsgID)
}

// Edit is one text replacement as it travels on the wire. textedit.Edit is the same pair once decoded.
type Edit struct {
	OldText string `json:"oldText"`
	NewText string `json:"newText"`
}

// EditParams are the parameters of an edit request.
type EditParams struct {
	Path  string `json:"path"`
	Edits []Edit `json:"edits"`
}

// ReadParams are the parameters of a read request.
type ReadParams struct {
	Path string `json:"path"`
}

// WriteParams are the parameters of a write request.
type WriteParams struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

// BashParams are the parameters of a bash request.
type BashParams struct {
	Command string `json:"command"`
	// Timeout is a whole number of seconds, not a time.Duration: it crosses the wire as a JSON
	// number, and 0 means "the bridge's own default" rather than no timeout.
	Timeout int64 `json:"timeout"`
}

// LSPParams are the parameters of an LSP request.
type LSPParams struct {
	Raw     jsontext.Value `json:"raw"`               // raw JSON-RPC message
	Command string         `json:"command,omitempty"` // LSP server command (first request only)
	Args    []string       `json:"args,omitempty"`    // LSP server args (first request only)
}
