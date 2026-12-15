package httputil

// Server-Sent Events (SSE) frame the event streams this server answers with. The caller
// chooses the payload: JSON or EventJSON for structured data, Data for plain text.

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
)

// SSE represents an active event-stream response.
type SSE struct {
	w       http.ResponseWriter
	flusher http.Flusher
}

// NewSSE initializes the response as an event stream, and returns ok=false when the
// ResponseWriter cannot flush. X-Accel-Buffering is off, because a proxy that buffers the
// stream withholds every frame until it ends.
func NewSSE(w http.ResponseWriter) (s *SSE, ok bool) {
	flusher, canFlush := w.(http.Flusher)
	if !canFlush {
		return nil, false
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	return &SSE{w: w, flusher: flusher}, true
}

// StartSSE is NewSSE plus the refusal every stream route gives a non-flushable writer: the status
// and the sentence live here so a call site does not repeat them. A route that answers
// differently — one that owes a typed frame first — uses NewSSE.
func StartSSE(w http.ResponseWriter) (*SSE, bool) {
	sse, ok := NewSSE(w)
	if !ok {
		JSONError(w, http.StatusInternalServerError, "streaming not supported")
	}
	return sse, ok
}

// Data writes a single frame with the given payload. A write error usually means the
// client has disconnected.
func (s *SSE) Data(payload string) error {
	_, err := fmt.Fprintf(s.w, "data: %s\n\n", payload)
	if err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

// JSON writes a frame containing the JSON-encoded value v. A value that will not encode
// leaves the frame unwritten.
func (s *SSE) JSON(v any) {
	if data, err := json.Marshal(v); err == nil {
		_ = s.Data(string(data))
	}
}

// Event writes a named frame. A write error means the client has disconnected.
func (s *SSE) Event(name, payload string) error {
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, payload); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

// EventJSON writes a named frame containing the JSON-encoded value v, and omits it when v
// will not encode.
func (s *SSE) EventJSON(name string, v any) {
	if data, err := json.Marshal(v); err == nil {
		_ = s.Event(name, string(data))
	}
}
