package main

// wsframe: an event named outside its frame home, and a frame built by hand.

import (
	"strings"
	"testing"
)

// frameVocab renders the sealed vocabulary the rule reads: goEvents refuses one under 20 names, so the
// fixture carries a real one rather than a stub the population guard would reject.
func frameVocab() string {
	vocab := "package types\n\nconst (\n\tWSTypeStatus WSMessageType = \"status\"\n"
	for i := range 24 {
		vocab += "\tWSTypePad" + string(rune('a'+i)) + " WSMessageType = \"pad_" + string(rune('a'+i)) + "\"\n"
	}
	return vocab + ")\n"
}

// scanFrames runs the frame rule over a fixture. A matcher that cannot read the tree fails the test
// rather than printing a clean count.
func scanFrames(t *testing.T, root string) ([]Finding, int) {
	t.Helper()
	findings, checked, err := scanWSFrameLiterals(root)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	return findings, checked
}

func TestRuleWSFrame_FramesAreNamedByTheVocabularyNotByHand(t *testing.T) {
	withSmallMinGoFiles(t)
	root := writeFixture(t, map[string]string{
		"backend/types/sse.go": "package types\n\nconst (\n\tSSETypeStatus SSEMessageType = \"status\"\n\tSSETypeProgress SSEMessageType = \"progress\"\n\tSSETypeProgress SSEMessageType = \"progress\"\n\tSSETypeDone SSEMessageType = \"done\"\n)\n",
		"backend/types/ws.go":  frameVocab(),
		"backend/stream/app_stream.go": `package stream

func known() map[string]any   { return map[string]any{"type": "status", "task_id": id} }
func unknown() map[string]any { return map[string]any{"type": "brand_new_event"} }
func sealed() map[string]any  { return appFrame(types.WSTypeStatus, nil) }
func shortcut() map[string]any { return appFrame("status", nil) }
`,
		// The clone stream is its own protocol with its own vocabulary. Its handler builds frames too,
		// so it is a home of this rule — and the finding must name SSEType, not the WebSocket's names.
		"backend/api/project.go": `package api

func c() map[string]any { return map[string]any{"type": "progress"} }
`,
	})
	findings, checked := scanFrames(t, root)
	// Four frames built in the stream package — two inline, one sealed, one shortcut — and the SSE
	// site outside the package is not part of the population at all.
	if checked != 5 {
		t.Errorf("frames examined = %d, want 5 (four app-stream, one clone stream)", checked)
	}
	if len(findings) != 4 {
		t.Fatalf("findings = %+v, want three inline names and the shortcut", findings)
	}
	var sseNamed int
	for _, f := range findings {
		if strings.Contains(f.File, "backend/api") && strings.Contains(f.Detail, "types.SSEType constant") {
			sseNamed++
		}
	}
	if sseNamed != 1 {
		t.Errorf("a clone-stream frame must be reported against its own vocabulary: %+v", findings)
	}
	var secondSpelling, unseen, builder int
	for _, f := range findings {
		switch {
		case strings.Contains(f.Why, "second spelling"):
			secondSpelling++
		case strings.Contains(f.Why, "parity rule never sees it"):
			unseen++
		case strings.Contains(f.Detail, "appFrame is given a string"):
			builder++
		}
	}
	// Two of the four are "a constant exists and was not used" — one per protocol, since each home is
	// named against its own vocabulary.
	if secondSpelling != 2 || unseen != 1 || builder != 1 {
		t.Errorf("the three shapes must be told apart — a name the vocabulary owns is not a name it has "+
			"never heard: %+v", findings)
	}
}

// A rule whose population is "literals found" reports a clean tree as a broken matcher, so the population
// is frames built. With no frame in the scanned package at all, the only honest answer is that the matcher
// stopped matching.
// An event emitted from outside a frame home is an escape hatch: the name never
// reaches the vocabulary, so the parity rule silently stops comparing it.
func TestRuleWSFrame_FlagsAnEventNamedOutsideAFrameHome(t *testing.T) {
	withSmallMinGoFiles(t)
	root := writeFixture(t, map[string]string{
		"backend/types/ws.go":          frameVocab(),
		"backend/types/sse.go":         "package types\n\nconst (\n\tSSETypeStatus SSEMessageType = \"status\"\n\tSSETypeDone SSEMessageType = \"done\"\n)\n",
		"backend/stream/app_stream.go": "package stream\n\nfunc f() map[string]any { return appFrame(types.WSTypeStatus, nil) }\n",
		"backend/exec/summarize.go": `package exec

func a() { send(types.StreamEvent{Type: "brand_new_event"}) }
func b() { send(types.StreamEvent{Type: types.WSTypeStatus}) }
`,
	})
	findings, checked := scanFrames(t, root)
	if !contains(details(findings), `event "brand_new_event" is emitted by a literal StreamEvent Type, not a types.WSType constant`) {
		t.Errorf("an event named outside a frame home was not reported: %v", details(findings))
	}
	// The sealed sibling must not be reported, and both shapes count toward the population.
	if len(findings) != 1 {
		t.Errorf("findings = %v, want only the literal", details(findings))
	}
	if checked < 2 {
		t.Errorf("population = %d, want the sealed and the literal shape both counted", checked)
	}
}

func TestRuleWSFrame_RefusesATreeWithNoFramesAtAll(t *testing.T) {
	withSmallMinGoFiles(t)
	root := writeFixture(t, map[string]string{
		"backend/types/ws.go":          "package types\n\nconst (\n\tWSTypeStatus WSMessageType = \"status\"\n)\n",
		"backend/stream/app_stream.go": "package stream\n\nfunc nothing() int { return 0 }\n",
	})
	if _, _, err := scanWSFrameLiterals(root); err == nil {
		t.Fatal("a scan that found no frame must fail, not print a clean count")
	}
}
