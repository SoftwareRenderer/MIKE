package git

// The cut is what a block revert hands to `git apply --reverse`, so these assert the emitted patch text
// itself, not just which spans were found (docs/git-operations.md → Revert one change block).

import (
	"errors"
	"strings"
	"testing"
)

const unlimited = 1 << 30

// parsedBlocks returns the spans the shared grammar gives a patch's runs, in row order.
func parsedBlocks(t *testing.T, patch string) []DiffBlock {
	t.Helper()
	var out []DiffBlock
	for _, f := range parseForTest(t, patch) {
		for _, r := range f.Rows {
			if r.Block != nil {
				out = append(out, *r.Block)
			}
		}
	}
	return out
}

// TestRestrictAgreesWithTheGrammarOnEveryRun is the one agreement between the two walks over a patch: the
// grammar decides what a run is, and the cutter has to agree, or the spans the panel was given would name
// runs the cutter cannot find.
func TestRestrictAgreesWithTheGrammarOnEveryRun(t *testing.T) {
	patches := []string{
		header + "@@ -1,4 +1,4 @@\n one\n-two\n+TWO\n three\n",
		header + "@@ -1,2 +1,4 @@\n one\n+two\n+three\n two\n",
		header + "@@ -1,4 +1,2 @@\n one\n-two\n-three\n four\n",
		header + "@@ -4,0 +5,2 @@\n+five\n+six\n",
		header + "@@ -1,6 +1,7 @@\n one\n-a\n+A\n two\n three\n+inserted\n four\n",
		header + "@@ -1,2 +1,3 @@\n one\n+two\n three\n" + "@@ -20,2 +21,3 @@\n twenty\n+twenty-one\n twenty-two\n",
		header + "@@ -1,2 +1,2 @@\n one\n-old\n+new\n\\ No newline at end of file\n",
	}
	for _, patch := range patches {
		want := parsedBlocks(t, patch)
		if len(want) == 0 {
			t.Fatalf("the grammar found no run in:\n%s", patch)
		}
		cut, err := RestrictPatchToBlocks(patch, want, unlimited)
		if err != nil {
			t.Fatalf("cut: %v\npatch:\n%s", err, patch)
		}
		if len(cut.Missing) != 0 {
			t.Errorf("the cutter lost runs %+v\npatch:\n%s", cut.Missing, patch)
		}
		// The emitted hunks are the answer: one per run the grammar found, in the patch's own order.
		if n := strings.Count(cut.Text, "\n@@ "); n != len(want) {
			t.Errorf("the cut holds %d hunks, want the %d runs the grammar found:\n%s", n, len(want), cut.Text)
		}
	}
}

func TestRestrictEmitsOneContextFreeHunkPerRun(t *testing.T) {
	patch := header + "@@ -1,8 +1,9 @@\n one\n two\n-a\n+A\n three\n four\n five\n+six\n seven\n"
	cut, err := RestrictPatchToBlocks(patch, parsedBlocks(t, patch)[:1], unlimited)
	if err != nil {
		t.Fatalf("cut: %v", err)
	}
	want := `diff --git a/file.txt b/file.txt
index 1234567..abcdefg 100644
--- a/file.txt
+++ b/file.txt
@@ -3,1 +3,1 @@
-a
+A
`
	if cut.Text != want {
		t.Errorf("cut patch =\n%s\nwant\n%s", cut.Text, want)
	}
	if strings.Contains(cut.Text, " one") {
		t.Error("the cut carried a context line, so the revert would write the whole hunk")
	}
}

func TestRestrictKeepsTheNoNewlineMarkerWithItsRun(t *testing.T) {
	patch := header + "@@ -1,2 +1,2 @@\n one\n-old\n+new\n\\ No newline at end of file\n"
	cut, err := RestrictPatchToBlocks(patch, parsedBlocks(t, patch), unlimited)
	if err != nil {
		t.Fatalf("cut: %v", err)
	}
	if !strings.HasSuffix(cut.Text, "+new\n\\ No newline at end of file\n") {
		t.Errorf("cut patch lost the marker:\n%s", cut.Text)
	}
}

func TestRestrictKeepsRunsInPatchOrder(t *testing.T) {
	patch := header + "@@ -1,6 +1,7 @@\n one\n-a\n+A\n two\n three\n+inserted\n four\n"
	blocks := parsedBlocks(t, patch)
	// Asked for in the other order, because the request is a click order and the patch has its own.
	cut, err := RestrictPatchToBlocks(patch, []DiffBlock{blocks[1], blocks[0]}, unlimited)
	if err != nil {
		t.Fatalf("cut: %v", err)
	}
	firstOld := strings.Index(cut.Text, "@@ -2,1")
	secondOld := strings.Index(cut.Text, "@@ -4,0")
	if firstOld < 0 || secondOld < 0 || firstOld > secondOld {
		t.Errorf("hunks are out of order:\n%s", cut.Text)
	}
}

func TestRestrictReportsASpanThePatchDoesNotHold(t *testing.T) {
	// The stale-panel case: the reader's row numbers no longer name a run, so nothing is written and the
	// answer says so rather than reverting the nearest thing it could find.
	patch := header + "@@ -1,4 +1,4 @@\n one\n-two\n+TWO\n three\n"
	stale := DiffBlock{OldStart: 99, OldLines: 1, NewStart: 99, NewLines: 1}
	cut, err := RestrictPatchToBlocks(patch, []DiffBlock{stale}, unlimited)
	if err != nil {
		t.Fatalf("cut: %v", err)
	}
	if len(cut.Missing) != 1 || cut.Missing[0] != stale {
		t.Errorf("missing = %+v, want the stale span", cut.Missing)
	}
	if cut.Text != "" {
		t.Errorf("a refused cut still produced a patch:\n%s", cut.Text)
	}
}

func TestRestrictRefusesAChangeWithNoHEADSide(t *testing.T) {
	cases := map[string]string{
		"created": `diff --git a/new.txt b/new.txt
new file mode 100644
index 0000000..abcdefg
--- /dev/null
+++ b/new.txt
@@ -0,0 +1,2 @@
+one
+two
`,
		"deleted": `diff --git a/gone.txt b/gone.txt
deleted file mode 100644
index abcdefg..0000000
--- a/gone.txt
+++ /dev/null
@@ -1,2 +0,0 @@
-one
-two
`,
		"moved": `diff --git a/b.txt b/b.txt
similarity index 90%
rename from a.txt
rename to b.txt
index abcdefg..abcdefh 100644
--- a/a.txt
+++ b/b.txt
@@ -1,2 +1,2 @@
 one
-two
+TWO
`,
		"binary": `diff --git a/pic.png b/pic.png
index abcdefg..abcdefh 100644
Binary files a/pic.png and b/pic.png differ
`,
		"two files": header + "@@ -1,2 +1,2 @@\n one\n-a\n+A\n" +
			"diff --git a/other.txt b/other.txt\n@@ -1,2 +1,2 @@\n x\n-y\n+Y\n",
	}
	for name, patch := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := RestrictPatchToBlocks(patch, []DiffBlock{{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1}}, unlimited); !errors.Is(err, ErrNotPlainEdit) {
				t.Errorf("err = %v, want ErrNotPlainEdit", err)
			}
		})
	}
}

func TestRestrictRefusesAnEmptyPatchAndABlockThatNamesNothing(t *testing.T) {
	if _, err := RestrictPatchToBlocks("", []DiffBlock{{OldStart: 1, OldLines: 1, NewStart: 1, NewLines: 1}}, unlimited); !errors.Is(err, ErrNoChanges) {
		t.Errorf("empty patch: err = %v, want ErrNoChanges", err)
	}
	if _, err := RestrictPatchToBlocks(header+"@@ -1,1 +1,1 @@\n only\n", nil, unlimited); !errors.Is(err, ErrNoChanges) {
		t.Errorf("no blocks asked for: err = %v, want ErrNoChanges", err)
	}
	patch := header + "@@ -1,3 +1,3 @@\n one\n-two\n+TWO\n three\n"
	// A run with nothing on either side is not a change, and a negative count is not a number.
	for _, bad := range []DiffBlock{{}, {OldStart: 1, OldLines: -1, NewStart: 1, NewLines: 1}, {OldStart: 0, OldLines: 2, NewStart: 1, NewLines: 1}} {
		if _, err := RestrictPatchToBlocks(patch, []DiffBlock{bad}, unlimited); !errors.Is(err, ErrNotPlainEdit) {
			t.Errorf("block %+v: err = %v, want ErrNotPlainEdit", bad, err)
		}
	}
}

func TestRestrictRefusesAPatchOverTheBound(t *testing.T) {
	var body strings.Builder
	body.WriteString(header + "@@ -1,102 +1,202 @@\n")
	for i := 0; i < 100; i++ {
		body.WriteString("-old line\n")
		body.WriteString("+new line\n")
	}
	patch := body.String()
	blocks := parsedBlocks(t, patch)
	if len(blocks) != 1 {
		t.Fatalf("the fixture holds %d runs, want one dense one", len(blocks))
	}
	if _, err := RestrictPatchToBlocks(patch, blocks, 64); !errors.Is(err, ErrPatchTooLarge) {
		t.Errorf("err = %v, want ErrPatchTooLarge", err)
	}
	cut, err := RestrictPatchToBlocks(patch, blocks, unlimited)
	if err != nil {
		t.Fatalf("the same cut under no bound: %v", err)
	}
	if cut.Text == "" {
		t.Error("the unbounded cut produced nothing")
	}
}
