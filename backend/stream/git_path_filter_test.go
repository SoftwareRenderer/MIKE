package stream

import (
	"path/filepath"
	"testing"

	"mike/backend/git"
)

// TestIsInternalFile covers the paths a diff panel hides: a .git path and a flight recorder file.
func TestIsInternalFile(t *testing.T) {
	tests := []struct {
		path     string
		expected bool
	}{
		// An ordinary file is not internal.
		{"main.go", false},
		{"src/main.go", false},
		{"README.md", false},
		{"data/kanban.db", false},
		{"kanban.trace.bak", false},  // not the exact name
		{"trace/kanban.trace", true}, // basename is kanban.trace, matches

		// A .git path is internal, through isGitPath.
		{".git/index", true},
		{".git/HEAD", true},
		{"vendor/lib/.git", true},

		// A flight recorder file is internal.
		{"kanban.trace", true},
		{"kanban.trace.old", true},
		{"data/kanban.trace", true},
		{"data/kanban.trace.old", true},
		{"tmp/kanban.trace", true},
		{"tmp/kanban.trace.old", true},
	}

	for _, tc := range tests {
		t.Run(tc.path, func(t *testing.T) {
			got := git.IsInternalFile(tc.path)
			if got != tc.expected {
				t.Errorf("git.IsInternalFile(%q) = %v, want %v", tc.path, got, tc.expected)
			}
		})
	}
}

// TestFilterInternalPathsFromHashes: a task_diff_stats hash map holds no internal path.
func TestFilterInternalPathsFromHashes(t *testing.T) {
	hashes := map[string]string{
		"main.go":              "abc123",
		".git/index":           "git123",
		"src/utils.ts":         "def456",
		".git/objects/pack.xz": "git456",
		"vendor/lib/.git":      "git789",
		"README.md":            "ghi789",
		"kanban.trace":         "trace123",
		"kanban.trace.old":     "trace456",
		"data/kanban.trace":    "trace789",
	}

	filtered := filterInternalPathsFromHashes(hashes)

	// An ordinary file stays.
	if _, ok := filtered["main.go"]; !ok {
		t.Error("expected main.go in filtered hashes")
	}
	if _, ok := filtered["src/utils.ts"]; !ok {
		t.Error("expected src/utils.ts in filtered hashes")
	}
	if _, ok := filtered["README.md"]; !ok {
		t.Error("expected README.md in filtered hashes")
	}

	// No .git path stays.
	if _, ok := filtered[".git/index"]; ok {
		t.Error("did not expect .git/index in filtered hashes")
	}
	if _, ok := filtered[".git/objects/pack.xz"]; ok {
		t.Error("did not expect .git/objects/pack.xz in filtered hashes")
	}
	if _, ok := filtered["vendor/lib/.git"]; ok {
		t.Error("did not expect vendor/lib/.git in filtered hashes")
	}

	// No flight recorder file stays.
	if _, ok := filtered["kanban.trace"]; ok {
		t.Error("did not expect kanban.trace in filtered hashes")
	}
	if _, ok := filtered["kanban.trace.old"]; ok {
		t.Error("did not expect kanban.trace.old in filtered hashes")
	}
	if _, ok := filtered["data/kanban.trace"]; ok {
		t.Error("did not expect data/kanban.trace in filtered hashes")
	}

	if len(filtered) != 3 {
		t.Errorf("expected 3 entries, got %d: %v", len(filtered), filtered)
	}
}

// TestFilterInternalPathsFromList: a task_diff_stats path list holds no internal path.
func TestFilterInternalPathsFromList(t *testing.T) {
	paths := []string{
		"main.go",
		".git/index",
		"src/utils.ts",
		".git/refs/heads/main",
		"vendor/lib/.git",
		"README.md",
		"kanban.trace",
		"kanban.trace.old",
		"data/kanban.trace",
	}

	filtered := filterInternalPathsFromList(paths)

	expected := []string{"main.go", "src/utils.ts", "README.md"}
	if len(filtered) != len(expected) {
		t.Fatalf("expected %d entries, got %d: %v", len(expected), len(filtered), filtered)
	}
	for i, p := range expected {
		if filtered[i] != p {
			t.Errorf("filtered[%d] = %q, want %q", i, filtered[i], p)
		}
	}
}

func TestWatchedInternalPathIsJudgedFromTheProjectRoot(t *testing.T) {
	root := filepath.Join(string(filepath.Separator), "work", "repo")
	for _, tc := range []struct {
		abs  string
		want bool
	}{
		{filepath.Join(root, ".git", "index"), true},
		{filepath.Join(root, "vendor", "lib", ".git"), true},
		{filepath.Join(root, "data", "kanban.trace"), true},
		{filepath.Join(root, "src", "main.go"), false},
		{filepath.Join(root, "kanban.trace.bak"), false},
	} {
		if got := isInternalPathInProject(tc.abs, root); got != tc.want {
			t.Errorf("isInternalPathInProject(%q, %q) = %v, want %v", tc.abs, root, got, tc.want)
		}
	}
}
