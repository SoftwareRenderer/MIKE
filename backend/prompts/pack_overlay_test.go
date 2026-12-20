package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dateField is the line base.tmpl and every pack's copy of it carry the task's creation date on.
const dateField = "{{.TaskCreationDate}}"

// The bundled language packs live in the sibling MIKE-extensions checkout and lay their templates over
// core's by name, so a field core renames makes every pack's base.tmpl fail to execute — and that
// failure costs one Info line and a prompt that quietly stays English.
func TestRenderSystemPrompt_BundledPacksRenderTheirOwnDateLine(t *testing.T) {
	withRealTemplates(t)
	prevDir, prevLocale := ActiveOverlay()
	t.Cleanup(func() { SetOverlay(prevDir, prevLocale) })

	root, err := filepath.Abs(filepath.Join("..", "..", "..", "MIKE-extensions", "i18n"))
	if err != nil {
		t.Fatalf("resolve the MIKE-extensions path: %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("MIKE-extensions is not checked out beside this repo (%s): %v", root, err)
	}

	data := baseSample()
	packs := 0
	for _, entry := range entries {
		dir := filepath.Join(root, entry.Name(), "prompts")
		raw, err := os.ReadFile(filepath.Join(dir, "base.tmpl"))
		if err != nil {
			continue
		}
		prefix, _, found := strings.Cut(firstLineContaining(string(raw), dateField), dateField)
		if !found {
			t.Errorf("%s: base.tmpl has no line carrying %s", entry.Name(), dateField)
			continue
		}
		packs++

		SetOverlay(dir, entry.Name())
		out, err := RenderSystemPrompt(data)
		if err != nil {
			t.Errorf("%s: RenderSystemPrompt: %v", entry.Name(), err)
			continue
		}
		if !strings.Contains(out, data.TaskCreationDate) {
			t.Errorf("%s: the rendered prompt lost the task's creation date:\n%s", entry.Name(), out)
		}
		// The pack's own label, not core's, is what proves its template rendered rather than
		// falling back. A pack that translates the label to English's wording is the one case
		// this cannot tell apart, and nothing broke in that case.
		if !strings.Contains(out, prefix+data.TaskCreationDate) {
			if strings.Contains(out, "Task creation date: "+data.TaskCreationDate) {
				t.Errorf("%s: core English answered for the pack's base.tmpl:\n%s", entry.Name(), out)
			} else {
				t.Errorf("%s: the pack's date line %q did not render:\n%s", entry.Name(), prefix, out)
			}
		}
	}
	if packs == 0 {
		t.Fatalf("no pack with a base.tmpl under %s", root)
	}
}

func firstLineContaining(text, needle string) string {
	for line := range strings.SplitSeq(text, "\n") {
		if strings.Contains(line, needle) {
			return line
		}
	}
	return ""
}
