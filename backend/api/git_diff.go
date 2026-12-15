package api

// The manifest a diff answer carries: per-file metadata with no diff content, so a panel can decide what
// to draw — hash, size, staged or untracked — before it asks for one file's text. The hash is the row's
// identity; the diff text is read per path, never bundled here (docs/api-contract.md → Diffs).

import (
	"strings"

	"mike/backend/git"
)

// stripUntrackedLines copies d without untracked file content, keeping LineCount for size reporting.
func stripUntrackedLines(d *git.TaskDiff) *git.TaskDiff {
	copy := *d
	copy.Untracked = make([]git.UntrackedFile, len(d.Untracked))
	for i, u := range d.Untracked {
		entry := u
		if len(u.Lines) > 0 {
			entry.LineCount = len(u.Lines)
			entry.Lines = nil
		}
		copy.Untracked[i] = entry
	}
	return &copy
}

// diffManifestFile is a single file entry in the diff manifest.
type diffManifestFile struct {
	Hash         string `json:"hash"`
	Type         string `json:"type"` // "tracked" or "untracked"
	Added        int    `json:"added,omitzero"`
	Removed      int    `json:"removed,omitzero"`
	Truncated    bool   `json:"truncated,omitzero"`
	OrigAdded    int    `json:"origAdded,omitzero"`
	OrigRemoved  int    `json:"origRemoved,omitzero"`
	LineCount    int    `json:"line_count,omitzero"`   // for untracked files
	FileSize     int64  `json:"file_size,omitzero"`    // for binary/large files
	IsBinary     bool   `json:"is_binary,omitzero"`    // true for binary files
	IsNew        bool   `json:"isNew,omitzero"`        // true when file is newly created
	IsDeleted    bool   `json:"isDeleted,omitzero"`    // true when file is deleted
	OrigPath     string `json:"origPath,omitzero"`     // the side a rename moved from
	Staged       bool   `json:"staged,omitzero"`       // true if file is staged in the index
	HasWorking   bool   `json:"hasWorking,omitzero"`   // true when the working tree changes the file
	HasCommitted bool   `json:"hasCommitted,omitzero"` // true when the branch changes the file since the base
}

// diffManifest is per-file metadata without diff content.
type diffManifest struct {
	Files     map[string]diffManifestFile `json:"files"`
	ShortStat string                      `json:"short_stat"`
	BaseRef   string                      `json:"base_ref,omitempty"`
}

// getStagedPaths returns the paths the index holds against HEAD.
func getStagedPaths(wm *git.WorktreeManager, taskID string) map[string]struct{} {
	if wm == nil {
		return nil
	}
	worktreePath, err := wm.WorktreePath(taskID)
	if err != nil {
		return nil
	}
	cmd := git.Command("", "-C", worktreePath, "diff", "--staged", "--name-only", "HEAD")
	out, err := cmd.CombinedOutput()
	if err != nil && !diffExitedWithChanges(err) {
		return nil
	}
	paths := make(map[string]struct{})
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		p := strings.TrimSpace(line)
		if p != "" {
			paths[p] = struct{}{}
		}
	}
	return paths
}

// buildDiffManifest builds the per-file manifest from a TaskDiff, with one hash per file.
func buildDiffManifest(d *git.TaskDiff, stagedPaths map[string]struct{}, baseRef string) diffManifest {
	manifest := diffManifest{
		Files:     make(map[string]diffManifestFile),
		ShortStat: d.ShortStat,
		BaseRef:   baseRef,
	}
	for path, f := range d.Tracked {
		if git.IsInternalFile(path) {
			continue
		}
		_, ok := stagedPaths[path]
		staged := stagedPaths != nil && ok
		entry := diffManifestFile{
			Hash:        git.ComputeFileHash(f),
			Type:        "tracked",
			Added:       f.Added,
			Removed:     f.Removed,
			Truncated:   f.Truncated,
			OrigAdded:   f.OrigAdded,
			OrigRemoved: f.OrigRemoved,
			IsNew:       f.IsNew,
			IsDeleted:   f.IsDeleted,
			OrigPath:    f.OrigPath,
			Staged:      staged,
		}
		if f.FileSize != nil {
			entry.FileSize = *f.FileSize
		}
		entry.IsBinary = f.IsBinary
		entry.HasWorking = f.HasWorking
		entry.HasCommitted = f.HasCommitted
		manifest.Files[path] = entry
	}
	for _, u := range d.Untracked {
		if git.IsInternalFile(u.Path) {
			continue
		}
		// A new file is both an addition in git diff and untracked; the tracked section wins.
		if _, exists := manifest.Files[u.Path]; exists {
			continue
		}
		lineCount := len(u.Lines)
		if u.OrigAdded > 0 {
			lineCount = u.OrigAdded
		}
		manifest.Files[u.Path] = diffManifestFile{
			Hash:      git.ComputeUntrackedHash(u),
			Type:      "untracked",
			LineCount: lineCount,
			FileSize:  u.FileSize,
			Added:     lineCount,
			Truncated: u.Truncated,
			OrigAdded: u.OrigAdded,
			IsBinary:  u.IsBinary,
		}
	}
	return manifest
}

// trackedFileResponse builds a tracked file's diff answer.
func trackedFileResponse(f *git.TrackedDiffFile) map[string]any {
	resp := map[string]any{
		"rows":      f.Rows,
		"truncated": f.Truncated,
	}
	if len(f.CommittedRows) > 0 {
		resp["committedRows"] = f.CommittedRows
	}
	if f.OrigAdded > 0 {
		resp["origAdded"] = f.OrigAdded
	}
	if f.OrigRemoved > 0 {
		resp["origRemoved"] = f.OrigRemoved
	}
	if f.IsBinary {
		resp["isBinary"] = true
	}
	if f.OrigPath != "" {
		resp["origPath"] = f.OrigPath
	}
	if f.FileSize != nil {
		resp["fileSize"] = *f.FileSize
	}
	if f.HasWorking {
		resp["hasWorking"] = true
	}
	if f.HasCommitted {
		resp["hasCommitted"] = true
	}
	return resp
}
