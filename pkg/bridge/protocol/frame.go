// Package protocol defines the wire format the host client and the in-container agent agree
// on: a 9-byte header (message ID, type, length) plus a typed payload. Chunk frames stream a
// body ahead of the result that closes it.
package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Message types, carried in the Type byte of the header.
const (
	TypeRequest      uint8 = 0x01
	TypeResult       uint8 = 0x02
	TypeChunk        uint8 = 0x03
	TypeError        uint8 = 0x04
	TypeNotification uint8 = 0x05
)

// MessageTypeName returns the name of a message type.
func MessageTypeName(t uint8) string {
	return messageTypeString(t)
}

func messageTypeString(t uint8) string {
	switch t {
	case TypeRequest:
		return "Request"
	case TypeResult:
		return "Result"
	case TypeChunk:
		return "Chunk"
	case TypeError:
		return "Error"
	case TypeNotification:
		return "Notification"
	default:
		return fmt.Sprintf("Unknown(%d)", t)
	}
}

// Frame is one protocol message.
type Frame struct {
	MsgID   uint32
	Type    uint8
	Payload []byte
}

// headerSize is the fixed frame header: MsgID (4 bytes) + Type (1) + Length (4).
const headerSize = 9

// MaxFramePayload bounds the payload of one frame. The length field is 4 bytes wide, so
// allocating from it before reading the bytes sizes the memory of the host by a number a peer
// claims.
const MaxFramePayload = 64 << 20

// MaxReadBytes bounds the body of one chunked response. handleRead refuses the file in the
// guest and the client stops collecting at the same number. A bound held only inside the
// container is no bound: an older bridge keeps streaming past it.
const MaxReadBytes = 16 << 20

// The two size refusals: a frame too large to read, and a response too large to send. Each is a
// sentinel so the reader on the other end of a pipe can tell a bound from a broken connection —
// backend/exec and the host client match ErrResponseTooLarge, and ReadFrame hands ErrFrameTooLarge to
// whichever half read the frame.
var (
	ErrFrameTooLarge    = errors.New("frame payload exceeds the bridge limit")
	ErrResponseTooLarge = errors.New("response exceeds the bridge limit")
)

// ReadFrame reads one frame from r. It returns io.ErrUnexpectedEOF when the reader ends in the
// middle of a frame.
func ReadFrame(r io.Reader) (*Frame, error) {
	header := make([]byte, headerSize)
	if _, err := io.ReadFull(r, header); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, io.ErrUnexpectedEOF
		}
		return nil, fmt.Errorf("read header: %w", err)
	}

	msgID := binary.BigEndian.Uint32(header[0:4])
	typ := header[4]
	length := binary.BigEndian.Uint32(header[5:9])

	if length > MaxFramePayload {
		return nil, fmt.Errorf("%w: %d bytes declared, limit %d", ErrFrameTooLarge, length, MaxFramePayload)
	}

	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, fmt.Errorf("read payload (%d bytes): %w", length, err)
		}
	}

	return &Frame{MsgID: msgID, Type: typ, Payload: payload}, nil
}

// WriteFrame writes one frame to w.
func WriteFrame(w io.Writer, f *Frame) error {
	header := make([]byte, headerSize)
	binary.BigEndian.PutUint32(header[0:4], f.MsgID)
	header[4] = f.Type
	binary.BigEndian.PutUint32(header[5:9], uint32(len(f.Payload)))

	if _, err := w.Write(header); err != nil {
		return fmt.Errorf("write header: %w", err)
	}
	if len(f.Payload) > 0 {
		if _, err := w.Write(f.Payload); err != nil {
			return fmt.Errorf("write payload: %w", err)
		}
	}
	return nil
}

// NewResult returns a Result frame for msgID.
func NewResult(msgID uint32, payload []byte) *Frame {
	return &Frame{MsgID: msgID, Type: TypeResult, Payload: payload}
}

// NewChunk returns a Chunk frame for msgID.
func NewChunk(msgID uint32, payload []byte) *Frame {
	return &Frame{MsgID: msgID, Type: TypeChunk, Payload: payload}
}

// NewError returns an Error frame for msgID carrying msg as its payload.
func NewError(msgID uint32, msg string) *Frame {
	return &Frame{MsgID: msgID, Type: TypeError, Payload: []byte(msg)}
}

// ErrorMsg returns the payload of an Error frame as text. It returns the empty string for a
// frame of any other type.
func (f *Frame) ErrorMsg() string {
	if f.Type != TypeError {
		return ""
	}
	return string(f.Payload)
}
