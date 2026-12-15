package protocol

import (
	"encoding/binary"
	"encoding/json/jsontext"
	"errors"
	"fmt"
)

// BashResult is the parsed result of a bash command.
type BashResult struct {
	ExitCode int32
	Meta     []byte // raw JSON metadata (optional)
}

// ParseBashResult parses a bash result payload.
// Format: [exitCode:4 BE int32][metaLen:4 BE][meta JSON bytes]
func ParseBashResult(payload []byte) (BashResult, error) {
	if len(payload) < 4 {
		return BashResult{}, fmt.Errorf("bash result too short (%d bytes)", len(payload))
	}
	exitCode := int32(binary.BigEndian.Uint32(payload[0:4]))
	if len(payload) == 4 {
		return BashResult{ExitCode: exitCode}, nil
	}
	if len(payload) < 8 {
		return BashResult{}, errors.New("bash result meta header too short")
	}
	metaLen := binary.BigEndian.Uint32(payload[4:8])
	if uint32(len(payload)) < 8+metaLen {
		return BashResult{}, errors.New("bash result meta truncated")
	}
	return BashResult{
		ExitCode: exitCode,
		Meta:     payload[8 : 8+metaLen],
	}, nil
}

// NewBashResult returns a bash result payload.
func NewBashResult(exitCode int32, metaJSON []byte) []byte {
	total := 4 + 4 + len(metaJSON) // exitCode + metaLen + meta
	payload := make([]byte, total)
	binary.BigEndian.PutUint32(payload[0:4], uint32(exitCode))
	binary.BigEndian.PutUint32(payload[4:8], uint32(len(metaJSON)))
	copy(payload[8:], metaJSON)
	return payload
}

// BashChunk is the parsed data of one bash output chunk.
type BashChunk struct {
	Stream uint8 // 0 = stdout, 1 = stderr
	Data   []byte
}

// ParseBashChunk parses a bash chunk payload.
// Format: [stream:1][data bytes]
func ParseBashChunk(payload []byte) (BashChunk, error) {
	if len(payload) < 1 {
		return BashChunk{}, errors.New("bash chunk too short")
	}
	return BashChunk{
		Stream: payload[0],
		Data:   payload[1:],
	}, nil
}

// NewBashChunk returns a bash chunk payload for one stream.
func NewBashChunk(stream uint8, data []byte) []byte {
	payload := make([]byte, 1+len(data))
	payload[0] = stream
	copy(payload[1:], data)
	return payload
}

// Uint64Result parses the 8-byte result payload of a write or edit call.
func Uint64Result(payload []byte) (uint64, error) {
	if len(payload) != 8 {
		return 0, fmt.Errorf("uint64 result: expected 8 bytes, got %d", len(payload))
	}
	return binary.BigEndian.Uint64(payload), nil
}

// NewUint64Result returns n as the 8-byte result payload of a write or edit call.
func NewUint64Result(n uint64) []byte {
	payload := make([]byte, 8)
	binary.BigEndian.PutUint64(payload, n)
	return payload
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
