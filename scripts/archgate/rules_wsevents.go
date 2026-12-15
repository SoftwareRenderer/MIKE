package main

// wsevents holds the app-stream vocabulary rule: the two frontend declarations that are the browser's
// list of what it dispatches, and the Go constants it compares them against. wsframe seals the spelling
// of those names; this rule holds their presence, in both directions.

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// scanWSEvents reports a Go app-stream event that no frontend code names. The reverse direction
// lands with the TypeScript union in Phase 4: the browser currently compares `.type` against 43
// literals, 23 of which belong to the terminal WebSocket, the extension channel or plain JSON, so
// "TS names an event Go does not define" is not yet a question with a clean answer (F9).
func scanWSEvents(root string) ([]Finding, int, error) {
	events, err := goEvents(root)
	if err != nil {
		return nil, 0, err
	}
	frontendNames, err := frontendTypeStrings(root)
	if err != nil {
		return nil, 0, err
	}
	union, err := tsEventUnion(root)
	if err != nil {
		return nil, 0, err
	}
	var out []Finding
	for name, where := range events {
		if !frontendNames[name] {
			out = append(out, Finding{
				File: where.file, Line: where.line, Detail: "event " + name + " is never read by the frontend",
				Why: "a broadcast nobody listens to is either dead code or a UI panel that silently stopped updating",
			})
		}
		if _, inUnion := union[name]; !inUnion {
			out = append(out, Finding{
				File: where.file, Line: where.line, Detail: "event " + name + " is missing from the frontend's AppStreamEventType union",
				Why: "the union is the browser's declared list of what it dispatches; an event absent from it is " +
					"a frame the dispatcher's type does not admit, so a comparison against it stops compiling",
			})
		}
	}
	for name, where := range union {
		if _, defined := events[name]; !defined {
			out = append(out, Finding{
				File: where.file, Line: where.line, Detail: "the frontend's union declares " + name + ", which no Go constant defines",
				Why: "the dispatcher branch for it can never run, and the frame that would have carried it is " +
					"rejected by the type the union gives the parsed message",
			})
		}
	}
	slices.SortFunc(out, func(a, b Finding) int { return cmp.Compare(a.Detail, b.Detail) })
	return out, len(events) + len(union), nil
}

// appStreamUnion is the file where the browser declares the frame names it dispatches. It is a declaration
// rather than a grep over 43 `.type === 'x'` literals because those literals belong to three sockets, the
// clone stream's SSE events and the offline queue's action names as well, and a reverse check against that
// pile reports half the tree as inventing events.
const appStreamUnion = "frontend/src/lib/api/events.ts"

// streamEventUnion is the browser's second vocabulary declaration, for the per-task events that ride
// inside a task_event frame. Same trap as appStreamUnion: written down is not read.
const streamEventUnion = "frontend/src/lib/types/index.ts"

// unionNameByFile is the file-to-union map of those declarations. The block is stripped rather than the
// file, because lib/types/index.ts also holds real code and its readers still count.
var unionNameByFile = map[string]string{
	appStreamUnion:   "AppStreamEventType",
	streamEventUnion: "StreamEventType",
}

// stripUnion removes `export type <name> = 'a' | 'b' | … ;`. A union in a shape this does not recognize
// stays in the text, so an unrecognized name is reported as unread rather than excused.
func stripUnion(src, name string) string {
	lines := strings.Split(src, "\n")
	out := make([]string, 0, len(lines))
	dropping := false
	for _, line := range lines {
		if !dropping && strings.Contains(line, "export type "+name) {
			dropping = true
		}
		if dropping {
			if strings.Contains(line, ";") {
				dropping = false
			}
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// tsEventUnion reads the members of `export type AppStreamEventType = 'a' | 'b' | …`.
func tsEventUnion(root string) (map[string]loc, error) {
	raw, err := os.ReadFile(filepath.Join(root, appStreamUnion))
	if err != nil {
		return nil, err
	}
	out := map[string]loc{}
	member := regexp.MustCompile(`'([a-z][a-z_]*)'`)
	declared := false
	for i, line := range strings.Split(string(raw), "\n") {
		if !declared {
			declared = strings.Contains(line, "export type AppStreamEventType")
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "export") || strings.HasPrefix(strings.TrimSpace(line), "}") {
			break
		}
		for _, m := range member.FindAllStringSubmatch(line, -1) {
			out[m[1]] = loc{file: appStreamUnion, line: i + 1}
		}
		if strings.Contains(line, ";") {
			break
		}
	}
	// The real union is two dozen names; a handful means the declaration shape changed and the pattern
	// stopped matching, which must not be reported as a clean contract.
	if len(out) < 10 {
		return nil, fmt.Errorf("only %d union members found in %s — the matcher is wrong, not the tree", len(out), appStreamUnion)
	}
	return out, nil
}

type loc struct {
	file string
	line int
}

// goEvents collects the app-stream vocabulary: the WSType* constants and the string values they
// carry. That is the authoritative list the frontend mirrors.
func goEvents(root string) (map[string]loc, error) {
	files, err := goFiles(root)
	if err != nil {
		return nil, err
	}
	// The app-stream vocabulary only, from the package that owns it. F9's lesson: the agent adapter
	// protocol (pkg/agent EventType*) and the terminal WebSocket each have their own vocabulary and
	// their own consumers, and sweeping them in reports protocol events as unlistened-to broadcasts.
	// `WSTypeToken WSMessageType = "token"` — the named type sits between the identifier and the
	// value, so a pattern that expects `=` next to the name finds nothing and reports a clean tree.
	reConst := regexp.MustCompile(`WSType\w+\s+\w+\s*=\s*"([^"]+)"`)
	out := map[string]loc{}
	found := 0
	for _, rel := range files {
		if !strings.HasPrefix(rel, "backend/types/") {
			continue
		}
		for i, line := range read(root, rel) {
			m := reConst.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			out[m[1]] = loc{file: rel, line: i + 1}
			found++
		}
	}
	if found < 20 {
		return nil, fmt.Errorf("only %d WSType* constants found in backend/types — the matcher is wrong, not the tree", found)
	}
	return out, nil
}

// frontendTypeStrings reads every frontend source file for quoted strings, which is the superset a
// Go event name must appear in to count as "read by the frontend". Deliberately a superset: this
// rule asks only whether a broadcast has any listener at all.
func frontendTypeStrings(root string) (map[string]bool, error) {
	dir := filepath.Join(root, "frontend", "src")
	if _, err := os.Stat(dir); err != nil {
		return nil, errors.New("cannot read frontend/src")
	}
	out := map[string]bool{}
	reStr := regexp.MustCompile(`["']([a-z][a-z0-9_]{2,})["']`)
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if skipDirs[info.Name()] || (!strings.HasSuffix(path, ".ts") && !strings.HasSuffix(path, ".svelte")) {
			return nil
		}
		// A union declaration is not a consumer. Counting it as a reader would let the frontend silence
		// "nobody reads this broadcast" by writing the name down, which is the opposite of what the list is
		// for — and the app stream has two such declarations, not one.
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return nil
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		if unionName, declared := unionNameByFile[filepath.ToSlash(rel)]; declared {
			raw = []byte(stripUnion(string(raw), unionName))
		}
		for _, m := range reStr.FindAllStringSubmatch(string(raw), -1) {
			out[m[1]] = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("frontend/src yielded no strings — the matcher is wrong")
	}
	return out, nil
}
