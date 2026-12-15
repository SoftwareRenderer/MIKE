package term

// The frames that tell the operator what the terminal is doing, and how an image-preparation
// status reads in them.

import (
	"encoding/json/v2"
	"strings"

	"mike/backend/types"
)

// termStatusMessage encodes status text for the terminal's WebSocket channel with CR-LF line breaks, and
// terminates it. This channel is not a PTY, so nothing applies the ONLCR the shell's own bytes get, and
// xterm.js reads a lone LF as "down one row, same column".
func termStatusMessage(data string) []byte {
	msg, _ := json.Marshal(types.TerminalMessage{Type: "status", Data: statusLines(data)})
	return msg
}

// statusLines puts status text on whole rows. A lone CR is left as written: podman uses one to rewrite its
// own progress line in place.
func statusLines(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\n", "\r\n")
	if !strings.HasSuffix(s, "\r\n") {
		s += "\r\n"
	}
	return s
}

// termClosedMessage tells a client its shell is gone.
func termClosedMessage() []byte {
	msg, _ := json.Marshal(types.TerminalMessage{Type: "closed"})
	return msg
}

// imageStatusLabel names what an image-preparation event is doing, for the terminal's text channel, or
// reports false when the event carries nothing the reader needs, such as the completion marker or a
// failure the caller reports itself.
func imageStatusLabel(status types.SandboxImageStatus) (string, bool) {
	switch status.Phase {
	case types.SandboxImagePhaseBuilding:
		if status.Line != "" {
			return status.Line, true
		}
		return "Building sandbox image " + status.Image + "...", true
	case types.SandboxImagePhasePulling:
		if status.Line != "" {
			return status.Line, true
		}
		return "Pulling " + status.Image + "...", true
	}
	return "", false
}
