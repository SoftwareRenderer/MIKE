// Package toolresult provides pure utilities for truncating tool output.
package toolresult

import (
	"strings"
)

// MaxPreviewLines and MaxPreviewBytes are what a preview keeps. They are exported because a caller that
// skips Truncate must answer the same question Truncate answers, whether an output could be cut, and a
// copy of these numbers goes stale when they move.
const (
	MaxPreviewLines = 10
	MaxPreviewBytes = 1024
)

// Truncate limits a tool output string to at most MaxPreviewLines lines and MaxPreviewBytes bytes,
// and returns the preview, the original line and byte counts, and whether truncation was applied.
//
// The preview holds up to maxLines-1 lines plus a marker, where maxLines is the number of lines
// that fit in MaxPreviewBytes bytes, capped at MaxPreviewLines. When one line exceeds that, the
// preview is the first MaxPreviewBytes runes plus the marker.
func Truncate(output string) (preview string, originalLines int, originalBytes int, truncated bool) {
	originalLines = len(strings.Split(output, "\n"))
	originalBytes = len(output)

	if originalLines <= MaxPreviewLines && originalBytes <= MaxPreviewBytes {
		return output, originalLines, originalBytes, false
	}

	lines := strings.Split(output, "\n")

	// The loop counts a line's bytes together with its newline separator.
	var bytesAt1KB int
	byteTotal := 0
	for i, line := range lines {
		sep := 0
		if i > 0 {
			sep = 1
		}
		byteTotal += len(line) + sep
		if byteTotal > MaxPreviewBytes {
			bytesAt1KB = i
			break
		}
		bytesAt1KB = i + 1
	}

	maxLines := min(bytesAt1KB, MaxPreviewLines)

	if maxLines > 1 {
		preview = strings.Join(lines[:maxLines-1], "\n") + "\n... (truncated)"
	} else {
		// One long line is sliced on runes so a multi-byte rune is not split; the count is the
		// byte limit, read here as a rune count.
		runes := []rune(output)
		if len(runes) > MaxPreviewBytes {
			preview = string(runes[:MaxPreviewBytes]) + "... (truncated)"
		} else {
			preview = output + "... (truncated)"
		}
	}

	return preview, originalLines, originalBytes, true
}
