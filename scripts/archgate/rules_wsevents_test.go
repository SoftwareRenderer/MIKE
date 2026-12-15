package main

// wsevents: a broadcast nobody heard, and a vocabulary read in one direction only.

import (
	"testing"
)

// unionFixture renders the frontend's declared list of app-stream frame names.
// goEventConsts renders the Go side of the vocabulary fixture: one WSType constant per shared name
// plus one name only Go defines. The union fixture beside it decides which of the two drifts is left
// for the rule to find.
func goEventConsts() string {
	consts := "package types\n\nconst (\n"
	for _, n := range eventNames(24) {
		consts += "\tWSType_" + n + " WSMessageType = \"" + n + "\"\n"
	}
	return consts + "\tWSTypeOnlyGo WSMessageType = \"only_go\"\n)\n"
}

func unionFixture(names []string) string {
	out := "export type AppStreamEventType =\n"
	for i, n := range names {
		if i == 0 {
			out += "   '" + n + "'\n"
			continue
		}
		out += "    | '" + n + "'\n"
	}
	return out + ";\n"
}

// eventNames is the padded vocabulary the fixtures use: event_a … event_(n-1).
func eventNames(n int) []string {
	out := make([]string, 0, n)
	for i := range n {
		out = append(out, "event_"+string(rune('a'+i)))
	}
	return out
}

func TestRuleWSEvents_FlagsABroadcastNobodyHeard(t *testing.T) {
	withSmallMinGoFiles(t)
	events := "package types\n\nconst (\n"
	for i := range 25 {
		events += "\tWSTypeA" + string(rune('a'+i)) + " WSMessageType = \"event_" + string(rune('a'+i)) + "\"\n"
	}
	events += "\tWSTypeOrphan WSMessageType = \"orphan_event\"\n)\n"

	dirty := writeFixture(t, map[string]string{
		"backend/types/ws.go":            events,
		"frontend/src/api/app.ts":        "const t = \"event_a\";\n",
		"frontend/src/Panel.svelte":      "{#if msg.type === 'event_b'}x{/if}\n",
		"frontend/src/lib/api/events.ts": unionFixture(append(eventNames(25), "orphan_event")),
	})
	findings, checked, err := scanWSEvents(dirty)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if checked < 25 {
		t.Errorf("event vocabulary undercounted: %d", checked)
	}
	if len(findings) == 0 || !contains(details(findings), "orphan_event") {
		t.Fatalf("an unread broadcast must be reported: %+v", findings)
	}
	if contains(details(findings), "event_a") || contains(details(findings), "event_b") {
		t.Fatalf(".ts and .svelte readers both count as listeners: %+v", findings)
	}
}

func TestRuleWSEvents_RefusesATooSmallVocabulary(t *testing.T) {
	withSmallMinGoFiles(t)
	// The real vocabulary is two dozen constants. Finding three means the matcher stopped matching
	// the declaration shape — which is exactly what happened when the named type between the
	// identifier and the value was left out of the pattern.
	root := writeFixture(t, map[string]string{
		"backend/types/ws.go": "package types\n\nconst (\n\tWSTypeOne WSMessageType = \"one\"\n)\n",
		"frontend/src/app.ts": "const t = \"one\";\n",
	})
	if _, _, err := scanWSEvents(root); err == nil {
		t.Fatal("a collapsed vocabulary must fail the scan, not report clean")
	}
}

// The union is what makes the reverse direction answerable, so both directions are held: a frame the
// browser declares that Go never sends is a dispatcher branch that cannot run, and a Go name missing from
// the union is a frame the dispatcher's own type would reject.
func TestRuleWSEvents_UnionIsCheckedInBothDirections(t *testing.T) {
	withSmallMinGoFiles(t)
	root := writeFixture(t, map[string]string{
		"backend/types/ws.go": goEventConsts(),
		// Every literal reader for the shared 24, so the only findings left are the two drifts.
		"frontend/src/api/app.ts":        "const t = \"event_a\";\n",
		"frontend/src/lib/api/events.ts": unionFixture(append(eventNames(24), "only_frontend")),
	})
	findings, checked, err := scanWSEvents(root)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if checked != 25+25 {
		t.Errorf("names examined = %d, want both lists (25 Go + 25 union)", checked)
	}
	got := details(findings)
	if !contains(got, "the frontend's union declares only_frontend, which no Go constant defines") {
		t.Errorf("an event the frontend invented was not reported: %v", got)
	}
	if !contains(got, "event only_go is missing from the frontend's AppStreamEventType union") {
		t.Errorf("a Go event absent from the union was not reported: %v", got)
	}
}

func TestRuleWSEvents_ASecondUnionDeclarationIsNotAReader(t *testing.T) {
	withSmallMinGoFiles(t)
	root := writeFixture(t, map[string]string{
		"backend/types/ws.go": goEventConsts(),
		// The one real reader in the fixture — for the shared 24 only.
		"frontend/src/api/app.ts":        "const t = \"event_a\";\n",
		"frontend/src/lib/api/events.ts": unionFixture(append(eventNames(24), "only_go")),
		// The exec stream's second union declares only_go too, and nothing dispatches it. Were a
		// declaration counted as a reader, this fixture would look like a frontend that reads everything.
		"frontend/src/lib/types/index.ts": "export type StreamEventType =\n    | 'event_a'\n    | 'only_go'\n    ;\n\nexport function getToolDisplayName(n: string): string { return n }\n",
	})
	findings, _, err := scanWSEvents(root)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	got := details(findings)
	if !contains(got, "event only_go is never read by the frontend") {
		t.Errorf("a name declared in both unions and read by neither was excused: %v", got)
	}
	if contains(got, "event event_a is never read by the frontend") {
		t.Errorf("a name with a real reader was reported: %v", got)
	}
}

// A union the matcher cannot read must fail the scan: an empty list would otherwise look like a frontend
// that invented nothing.
func TestRuleWSEvents_RefusesAnUnreadableUnion(t *testing.T) {
	withSmallMinGoFiles(t)
	consts := "package types\n\nconst (\n"
	for _, n := range eventNames(24) {
		consts += "\tWSType_" + n + " WSMessageType = \"" + n + "\"\n"
	}
	consts += ")\n"
	root := writeFixture(t, map[string]string{
		"backend/types/ws.go":            consts,
		"frontend/src/api/app.ts":        "const t = \"event_a\";\n",
		"frontend/src/lib/api/events.ts": "export const somethingElse = 1;\n",
	})
	if _, _, err := scanWSEvents(root); err == nil {
		t.Fatal("an unreadable union must fail the scan, not report a clean contract")
	}
}
