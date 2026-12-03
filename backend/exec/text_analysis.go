package exec

import (
	"strings"
	"unicode"
)

// blockDetector watches the raw text blocks of one streaming response for a block that repeats exactly,
// which is wider than the sentences phraseDetector counts.
type blockDetector struct {
	buffer string
	maxLen int
}

func newBlockDetector() *blockDetector {
	return &blockDetector{
		maxLen: 4096,
	}
}

func (d *blockDetector) reset() {
	d.buffer = ""
}

func (d *blockDetector) check(text string) bool {
	d.buffer += text
	if len(d.buffer) > d.maxLen {
		d.buffer = d.buffer[len(d.buffer)-d.maxLen:]
	}

	if len(d.buffer) < 30 {
		return false
	}

	// Three consecutive copies of one block of at least 22 characters are a loop; the lower bound
	// leaves short repeated fragments alone.
	for size := 22; size <= len(d.buffer)/3; size++ {
		block := d.buffer[len(d.buffer)-size:]
		if len(d.buffer) >= 3*size &&
			d.buffer[len(d.buffer)-2*size:len(d.buffer)-size] == block &&
			d.buffer[len(d.buffer)-3*size:len(d.buffer)-2*size] == block {
			return true
		}
	}
	return false
}

// phraseDetector tracks the sentences and phrases seen within one streaming response, so exact
// repetition is detected while the response is still arriving.
type phraseDetector struct {
	seen    map[string]int // phrase -> occurrence count
	pending string         // incomplete sentence waiting for more text
	fired   bool           // already triggered for this response
}

// minPhraseWords is the shortest phrase tracked: a shorter one matches too much common text.
const minPhraseWords = 5

// newPhraseDetector builds an empty detector.
func newPhraseDetector() *phraseDetector {
	return &phraseDetector{
		seen: make(map[string]int),
	}
}

// maxPhraseRepeats is the number of times a phrase must repeat before firing.
const maxPhraseRepeats = 10

// reset drops every tracked phrase, ready for the next response.
func (d *phraseDetector) reset() {
	d.seen = make(map[string]int)
	d.pending = ""
	d.fired = false
}

// check feeds new text to the detector and reports whether one exact phrase has now repeated
// often enough. Once it fires, later calls return false until reset. The incomplete tail of the
// text stays pending for the next call.
func (d *phraseDetector) check(newText string) bool {
	if d.fired {
		return false
	}

	// The builder avoids an allocation when nothing was left pending, which is the common case.
	var b strings.Builder
	if d.pending != "" {
		b.WriteString(d.pending)
	}
	b.WriteString(newText)
	text := b.String()
	d.pending = ""

	segments := splitSentences(text)

	completeCount := len(segments)
	if completeCount > 0 {
		last := segments[completeCount-1]
		lastTrimmed := strings.TrimSpace(last)
		if len(lastTrimmed) == 0 || !isSentenceEnd(rune(lastTrimmed[len(lastTrimmed)-1])) {
			// An incomplete tail is kept for the next call.
			d.pending = last
			completeCount--
		}
	}

	for i := range completeCount {
		phrase := normalizePhrase(segments[i])
		if phrase == "" || len(strings.Fields(phrase)) < minPhraseWords {
			continue
		}

		d.seen[phrase]++
		if d.seen[phrase] >= maxPhraseRepeats {
			d.fired = true
			return true
		}
	}

	if len(d.pending) > maxPendingSize {
		d.pending = ""
	}

	return false
}

// maxPendingSize bounds phraseDetector.pending, so text with no sentence boundary cannot grow
// the buffer without limit.
const maxPendingSize = 16 * 1024

// splitSentences splits text into segments at sentence boundaries: ".!?" before whitespace or a
// newline, ".!?" before an uppercase letter, or a double newline. The last segment is kept even
// when the sentence is incomplete, so it can accumulate more text.
func splitSentences(text string) []string {
	runes := []rune(text)
	n := len(runes)
	var segments []string
	var current strings.Builder
	i := 0

	for i < n {
		r := runes[i]
		current.WriteRune(r)

		if isSentenceEnd(r) && i+1 < n {
			next := runes[i+1]
			if unicode.IsSpace(next) || (next >= 'A' && next <= 'Z') {
				i++
				for i < n && unicode.IsSpace(runes[i]) {
					i++
				}
				segments = append(segments, current.String())
				current.Reset()
				continue
			}
		}
		if r == '\n' && i+1 < n && runes[i+1] == '\n' {
			i++
			segments = append(segments, current.String())
			current.Reset()
			continue
		}
		i++
	}

	if current.Len() > 0 {
		segments = append(segments, current.String())
	}

	if len(segments) == 0 {
		segments = []string{text}
	}

	return segments
}

// normalizePhrase lowercases, trims whitespace and trailing punctuation, and collapses internal whitespace.
func normalizePhrase(s string) string {
	s = strings.ToLower(s)
	// Fields splits on any run of whitespace and Join writes single spaces, so one pass does both.
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	last := len(fields) - 1
	fields[last] = strings.TrimRight(fields[last], ".,!?;:")
	if fields[last] == "" && len(fields) == 1 {
		return ""
	}
	if fields[last] == "" {
		fields = fields[:last]
	}
	return strings.Join(fields, " ")
}

// isSentenceEnd reports whether a rune is sentence-ending punctuation.
func isSentenceEnd(r rune) bool {
	return r == '.' || r == '!' || r == '?'
}
