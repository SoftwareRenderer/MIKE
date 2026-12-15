package server

// The editor's gutter asks one question per working-tree line: did git diff HEAD touch it? The answer arrives
// as GET /api/fs/read's gutter_markers, derived from git.ParseUnifiedDiff() — the product's only diff grammar.
// These cases cover the shapes that grammar answers.

import (
	"encoding/json/v2"
	"net/http"
	"path/filepath"
	"testing"

	"mike/backend/testutil/testgit"
	"mike/backend/types"
)

// diffHeader is the lines every patch below repeats: git writes them before the first hunk.
const diffHeader = `diff --git a/f.txt b/f.txt
index 1234567..89abcde 100644
--- a/f.txt
+++ b/f.txt
`

func TestGutterMarkers(t *testing.T) {
	tests := []struct {
		name  string
		patch string
		want  map[int][]string
	}{
		{
			name:  "no diff has no markers",
			patch: "",
			want:  nil,
		},
		{
			name: "an added line marks itself",
			patch: diffHeader + `@@ -1,2 +1,3 @@
 a
+b
 c
`,
			want: map[int][]string{2: {"added"}},
		},
		{
			name: "a removed line marks the line it follows",
			patch: diffHeader + `@@ -1,3 +1,2 @@
 a
-b
 c
`,
			want: map[int][]string{1: {"removed"}},
		},
		{
			name: "a removal followed by an addition is one modification",
			patch: diffHeader + `@@ -1,3 +1,3 @@
 a
-b
+B
 c
`,
			want: map[int][]string{2: {"modified"}},
		},
		{
			// A line that exists is not removed, whatever the hunk counts against it.
			name: "several deletions replaced by one addition mark one line modified",
			patch: diffHeader + `@@ -1,4 +1,3 @@
 a
-b
-c
+B
 d
`,
			want: map[int][]string{2: {"modified"}},
		},
		{
			name: "a deletion at the top of a hunk marks the line before the hunk",
			patch: diffHeader + `@@ -5,2 +5 @@
-b
 c
`,
			want: map[int][]string{4: {"removed"}},
		},
		{
			name: "trailing deletions mark the last line the hunk kept",
			patch: diffHeader + `@@ -1,3 +1,2 @@
 a
 b
-c
`,
			want: map[int][]string{2: {"removed"}},
		},
		{
			name: "a second hunk marks inside its own lines, not the first hunk's",
			patch: diffHeader + `@@ -1,2 +1,3 @@
 a
+new
 b
@@ -20,2 +21,2 @@
-old
+newer
`,
			want: map[int][]string{2: {"added"}, 21: {"modified"}},
		},
		{
			name: "the no-newline notice shifts nothing",
			patch: diffHeader + `@@ -1,2 +1,2 @@
 a
-b
+B
\ No newline at end of file
`,
			want: map[int][]string{2: {"modified"}},
		},
		{
			name: "a rename keeps marking the new file's lines",
			patch: `diff --git a/old.txt b/new.txt
similarity index 90%
rename from old.txt
rename to new.txt
index 1234567..89abcde 100644
--- a/new.txt
+++ b/new.txt
@@ -1,2 +1,2 @@
 a
-b
+B
`,
			want: map[int][]string{2: {"modified"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := gutterMarkers(tt.patch)
			if len(got) != len(tt.want) {
				t.Fatalf("gutterMarkers() = %v, want %v", got, tt.want)
			}
			for line, kinds := range tt.want {
				if len(got[line]) != len(kinds) {
					t.Errorf("line %d = %v, want %v", line, got[line], kinds)
					continue
				}
				for i := range kinds {
					if got[line][i] != kinds[i] {
						t.Errorf("line %d = %v, want %v", line, got[line], kinds)
					}
				}
			}
		})
	}
}

func TestHandleFSReadGutterMarkers(t *testing.T) {
	s := testServer(t)

	tmpDir := t.TempDir()
	project := &types.Project{
		ID:   "test-project-gutter",
		Name: "Gutter Test Project",
		Path: tmpDir,
	}
	if err := s.store.CreateProject(project); err != nil {
		t.Fatal(err)
	}

	testgit.Git(t, tmpDir, "init")
	testgit.Git(t, tmpDir, "config", "user.email", "test@test.com")
	testgit.Git(t, tmpDir, "config", "user.name", "Test")

	originalContent := "line1\nline2\nline3\nline4\nline5\n"
	testFile := filepath.Join(tmpDir, "test.txt")
	writeTestFile(t, testFile, originalContent)
	testgit.Git(t, tmpDir, "add", "test.txt")
	testgit.Git(t, tmpDir, "commit", "-m", "initial")

	cookie, csrfToken := loginTestCSRF(t, s)

	t.Run("modified file returns gutter markers", func(t *testing.T) {
		modifiedContent := "line1\nline2-changed\nline3\nline5\nline6-new\n"
		writeTestFile(t, testFile, modifiedContent)

		req := testRequest(http.MethodGet, "/api/fs/read?path=test.txt&project=test-project-gutter", nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}

		var resp fsReadResponse
		if err := json.UnmarshalRead(rr.Body, &resp); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if resp.GutterMarkers == nil {
			t.Fatal("expected gutter markers, got nil")
		}

		if markers, ok := resp.GutterMarkers[2]; !ok || len(markers) == 0 {
			t.Errorf("expected marker on line 2, got %v", resp.GutterMarkers)
		} else if markers[0] != "modified" {
			t.Errorf("expected 'modified' on line 2, got %v", markers)
		}

		// Line 4 was deleted, so its "removed" marker sits on line 3, before the gap.
		if markers, ok := resp.GutterMarkers[5]; !ok || len(markers) == 0 {
			t.Errorf("expected marker on line 5 (added), got %v", resp.GutterMarkers)
		} else if markers[0] != "added" {
			t.Errorf("expected 'added' on line 5, got %v", markers)
		}
	})

	t.Run("unmodified file returns no markers", func(t *testing.T) {
		writeTestFile(t, testFile, originalContent)

		req := testRequest(http.MethodGet, "/api/fs/read?path=test.txt&project=test-project-gutter", nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}

		var resp fsReadResponse
		if err := json.UnmarshalRead(rr.Body, &resp); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if resp.GutterMarkers != nil {
			t.Errorf("expected no markers for unmodified file, got %v", resp.GutterMarkers)
		}
	})

	t.Run("untracked file returns no markers", func(t *testing.T) {
		untrackedFile := filepath.Join(tmpDir, "untracked.txt")
		writeTestFile(t, untrackedFile, "new content\n")

		req := testRequest(http.MethodGet, "/api/fs/read?path=untracked.txt&project=test-project-gutter", nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}

		var resp fsReadResponse
		if err := json.UnmarshalRead(rr.Body, &resp); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if resp.GutterMarkers != nil {
			t.Errorf("expected no markers for untracked file, got %v", resp.GutterMarkers)
		}
	})

	t.Run("ref parameter returns no gutter markers", func(t *testing.T) {
		req := testRequest(http.MethodGet, "/api/fs/read?path=test.txt&project=test-project-gutter&ref=HEAD", nil)
		withAuthCSRF(req, cookie, csrfToken)
		rr := testResponse(t, s, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rr.Code, rr.Body.String())
		}

		var resp fsReadResponse
		if err := json.UnmarshalRead(rr.Body, &resp); err != nil {
			t.Fatalf("failed to decode response: %v", err)
		}
		if resp.Content != originalContent {
			t.Errorf("expected original content, got %q", resp.Content)
		}
		if resp.GutterMarkers != nil {
			t.Errorf("expected no markers with ref param, got %v", resp.GutterMarkers)
		}
	})
}
