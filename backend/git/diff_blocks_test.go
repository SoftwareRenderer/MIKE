package git

// A block is one contiguous run of changed rows inside a hunk, and it is the unit one revert is asked for
// by (docs/git-operations.md → Revert one change block). Its spans are the identity a request names, so
// they are asserted in the convention the hunk's own @@ header writes: a side with nothing on it counts 0
// and names the line the change sits against.

import (
	"testing"
)

// blockWant is the span one run of changed rows must carry.
type blockWant struct {
	at   int // the index of the row the run starts on
	old  int
	oldN int
	new  int
	newN int
}

// assertBlocks walks the parsed rows and compares every run of changed rows against what is wanted. A run
// continues what its first row opened: a row with no block where one is wanted, or a block on a row that
// continues the run behind it, is a control naming the wrong lines — the second would let the operator
// revert half of a modified line.
func assertBlocks(t *testing.T, f TrackedDiffFile, want []blockWant) {
	t.Helper()
	isStart := func(i int) bool {
		if f.Rows[i].Variant == "context" {
			return false
		}
		return i == 0 || f.Rows[i-1].Variant == "context"
	}
	var got []blockWant
	for i, r := range f.Rows {
		switch {
		case isStart(i) && r.Block == nil:
			t.Fatalf("row %d (%s %q) opens a run and carries no block: %+v", i, r.Variant, r.Text, f.Rows)
		case !isStart(i) && r.Block != nil:
			t.Errorf("row %d (%s %q) carries a block but continues the run that opened behind it", i, r.Variant, r.Text)
		}
		if r.Block == nil {
			continue
		}
		if r.Variant == "context" {
			t.Errorf("row %d is context and carries a block: %+v", i, *r.Block)
		}
		got = append(got, blockWant{at: i, old: r.Block.OldStart, oldN: r.Block.OldLines, new: r.Block.NewStart, newN: r.Block.NewLines})
	}
	if len(got) != len(want) {
		t.Fatalf("blocks = %+v, want %+v", got, want)
	}
	for i, w := range want {
		g := got[i]
		if g != w {
			t.Errorf("block %d = %+v, want %+v", i, g, w)
		}
	}
}

const header = `diff --git a/file.txt b/file.txt
index 1234567..abcdefg 100644
--- a/file.txt
+++ b/file.txt
`

func TestParseBlocksModifiedPair(t *testing.T) {
	// A removed row followed directly by an added row is one change, so this one run carries one block.
	f := oneFile(t, header+`@@ -1,4 +1,4 @@
 one
-two
+TWO
 three
`)
	assertBlocks(t, f, []blockWant{{at: 1, old: 2, oldN: 1, new: 2, newN: 1}})
}

func TestParseBlocksPureInsertion(t *testing.T) {
	// The old side has no rows, so its start names the line the insertion sits after, the way git prints
	// `-2,0` for a hunk that consumes nothing from the old file.
	f := oneFile(t, header+`@@ -1,2 +1,4 @@
 one
+two
+three
 two
`)
	assertBlocks(t, f, []blockWant{{at: 1, old: 1, oldN: 0, new: 2, newN: 2}})
}

func TestParseBlocksPureDeletion(t *testing.T) {
	f := oneFile(t, header+`@@ -1,4 +1,2 @@
 one
-two
-three
 four
`)
	assertBlocks(t, f, []blockWant{{at: 1, old: 2, oldN: 2, new: 1, newN: 0}})
}

func TestParseBlocksHunkWithNoOldSideAtAll(t *testing.T) {
	// `@@ -4,0 +5,2 @@` is the header git writes for an insertion after old line 4. The counter has to
	// start one past it for the block to be written back as 4, not 3.
	f := oneFile(t, header+`@@ -4,0 +5,2 @@
+five
+six
`)
	assertBlocks(t, f, []blockWant{{at: 0, old: 4, oldN: 0, new: 5, newN: 2}})
}

func TestParseBlocksTwoRunsInOneHunk(t *testing.T) {
	f := oneFile(t, header+`@@ -1,6 +1,7 @@
 one
-a
+A
 two
 three
+inserted
 four
`)
	assertBlocks(t, f, []blockWant{
		{at: 1, old: 2, oldN: 1, new: 2, newN: 1},
		{at: 5, old: 4, oldN: 0, new: 5, newN: 1},
	})
}

func TestParseBlocksTwoHunksNumberFromTheirOwnSides(t *testing.T) {
	patch := header + "@@ -1,2 +1,3 @@\n one\n+two\n three\n" +
		"@@ -20,2 +21,3 @@\n twenty\n+twenty-one\n twenty-one\n"
	f := oneFile(t, patch)
	assertBlocks(t, f, []blockWant{
		{at: 1, old: 1, oldN: 0, new: 2, newN: 1},
		{at: 4, old: 20, oldN: 0, new: 22, newN: 1},
	})
}

func TestParseBlocksDeletedFileHasOneBlock(t *testing.T) {
	f := oneFile(t, `diff --git a/gone.txt b/gone.txt
deleted file mode 100644
--- a/gone.txt
+++ /dev/null
@@ -1,2 +0,0 @@
-one
-two
`)
	if !f.IsDeleted {
		t.Fatal("the file is not flagged deleted")
	}
	assertBlocks(t, f, []blockWant{{at: 0, old: 1, oldN: 2, new: 0, newN: 0}})
}

func TestParseBlocksTruncationTakesTheControlWithTheRows(t *testing.T) {
	// The panel's budget is spent from the end of a hunk, so a run that never reached the reader must not
	// leave a row naming it: a control there would revert lines behind a spinner.
	patch := header + "@@ -1,2 +1,6 @@\n one\n" +
		"+a\n+b\n+c\n+d\n"
	cut, truncated := truncateDiffLines(patch, 2)
	if len(truncated) != 1 {
		t.Fatalf("truncated = %v, want the one file cut", truncated)
	}
	f := oneFile(t, cut)
	assertBlocks(t, f, []blockWant{{at: 1, old: 1, oldN: 0, new: 2, newN: 2}})
	for _, r := range f.Rows {
		if r.Block != nil && r.Block.NewStart+r.Block.NewLines > 4 {
			t.Errorf("block %+v names rows the reader was not shown", *r.Block)
		}
	}
}

func TestParseBlocksAdjacentHunksDoNotMergeIntoOneRun(t *testing.T) {
	// The rows of two hunks sit next to each other once the @@ headers are dropped, so the header is what
	// closes a run — not the row that follows. Merged, one control would name lines from two places.
	patch := header + "@@ -1,1 +1,2 @@\n one\n+two\n" + "@@ -8,1 +9,2 @@\n eight\n+nine\n"
	f := oneFile(t, patch)
	var spans []blockWant
	for i, r := range f.Rows {
		if r.Block != nil {
			spans = append(spans, blockWant{at: i, old: r.Block.OldStart, oldN: r.Block.OldLines, new: r.Block.NewStart, newN: r.Block.NewLines})
		}
	}
	want := []blockWant{{at: 1, old: 1, oldN: 0, new: 2, newN: 1}, {at: 3, old: 8, oldN: 0, new: 10, newN: 1}}
	if len(spans) != len(want) || spans[0] != want[0] || spans[1] != want[1] {
		t.Fatalf("spans = %+v, want %+v", spans, want)
	}
}
