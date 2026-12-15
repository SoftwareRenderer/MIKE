package git

// The two text shapes a change summary is built from.

// PluralS returns "s" unless n is 1.

import (
	"strings"
)

func PluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// SplitLines splits file content into lines, dropping the trailing empty entry a final newline leaves,
// which is how the file is conventionally counted.
func SplitLines(content string) []string {
	lines := strings.Split(content, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}
