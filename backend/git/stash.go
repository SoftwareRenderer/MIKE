package git

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// PushStash stashes the worktree changes under message and returns the hash of the entry it created, found by
// diffing the stash list across the push: the stack is one per repository and holds the user's own entries, so
// the entry on top is not necessarily MIKE's.
// The caller holds the project stash mutex (LockProjectStash) — WithStash, a thread switch, whoever runs the
// sequence — never these methods: the lock is not reentrant (PopStashByHash calls DropStashByHash), and the unit
// of correctness is the list-then-write, not one git call.
func (wm *WorktreeManager) PushStash(repoPath, message string) (string, error) {
	before, err := wm.stashHashSet(repoPath)
	if err != nil {
		return "", fmt.Errorf("stash list: %w", err)
	}
	// `git stash push` refuses a tree with unmerged paths; the index, not git's wording, says so.
	if paths := wm.unmergedPaths(repoPath); len(paths) > 0 {
		return "", &PushConflictError{Paths: paths}
	}
	if out, err := wm.gitRunInGitDir(repoPath, "stash", "push", "-u", "-m", message); err != nil {
		return "", fmt.Errorf("stash push: %s", gitMessage(out, err))
	}
	entries, err := wm.listStashEntries(repoPath)
	if err != nil {
		return "", fmt.Errorf("stash list: %w", err)
	}
	var fresh []StashEntry
	for _, e := range entries { // newest first
		if !before[e.Hash] {
			fresh = append(fresh, e)
		}
	}
	for _, e := range fresh {
		if strings.Contains(e.Subject, message) {
			return e.Hash, nil
		}
	}
	switch len(fresh) {
	case 0:
		return "", ErrNothingToStash
	case 1:
		// git rewrapped the label; the one entry that appeared during this push is MIKE's.
		return fresh[0].Hash, nil
	default:
		return "", fmt.Errorf("stash push: %d entries appeared and none carries %q", len(fresh), message)
	}
}

// PopStashByHash restores the stash entry with this commit hash into dir's working tree and drops it, returning
// whether the entry was found. `git stash pop` pops stash@{0} with no idea who pushed it, so on a shared stack
// one merge restores another's work and keeps its own entry, with no error on either side — hence identity by
// hash. A failed apply leaves the entry on the stack: dropping what could not be applied turns a resolvable
// conflict into lost work. When the failure left unmerged paths the error is a *RestoreConflictError naming
// them; a refusal that left the tree alone is a *RestoreRefusedError carrying git's reason.
//
// The restore keeps the pushed work's staged/unstaged split: a plain apply returns a modification unstaged, and
// commit-and-done commits the index only.
// The caller holds the project stash mutex — see PushStash().
func (wm *WorktreeManager) PopStashByHash(dir, hash string) (bool, error) {
	if hash == "" {
		return false, nil
	}
	hash = strings.TrimSpace(hash)

	entries, err := wm.listStashEntries(dir)
	if err != nil {
		return false, fmt.Errorf("stash list: %w", err)
	}
	if !slices.ContainsFunc(entries, func(e StashEntry) bool { return e.Hash == hash || strings.HasPrefix(e.Hash, hash) }) {
		// Not an error: the entry was already dropped or swept. Callers use the result to decide
		// whether to say so, because silently continuing is how lost work stays lost.
		return false, nil
	}

	// A refused --index leaves the tree untouched, which is what makes the retry below safe.
	before, beforeOK := wm.porcelainStatus(dir)
	out, err := wm.gitRunInGitDir(dir, "stash", "apply", "--index", hash)
	if after, afterOK := wm.porcelainStatus(dir); err != nil && beforeOK && afterOK && before == after {
		out, err = wm.gitRunInGitDir(dir, "stash", "apply", hash)
	}
	if err != nil {
		// The entry is not dropped — see the doc comment. The unmerged index, not git's wording, is what
		// says the work reached the tree as well as staying on the stack.
		if paths := wm.unmergedPaths(dir); len(paths) > 0 {
			return true, &RestoreConflictError{Hash: hash, Paths: paths, GitMessage: gitMessage(out, err)}
		}
		return true, &RestoreRefusedError{Hash: hash, GitMessage: gitMessage(out, err)}
	}
	if err := wm.DropStashByHash(dir, hash); err != nil {
		// The work is already restored; a leftover entry is cosmetic, not data loss.
		return true, fmt.Errorf("stash applied but the entry could not be dropped: %w", err)
	}
	return true, nil
}

// porcelainStatus fingerprints dir's working tree, to tell a refused apply from a partial one.
func (wm *WorktreeManager) porcelainStatus(dir string) (string, bool) {
	out, err := Run(dir, "status", "--porcelain")
	return out, err == nil
}

// unmergedPaths lists the paths dir's index holds unmerged. Empty means nothing conflicted.
func (wm *WorktreeManager) unmergedPaths(dir string) []string {
	out, err := Run(dir, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil
	}
	var paths []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths
}

// listStashEntries parses "git stash list --format=%gd%x00%H%x00%gs" output.
func (wm *WorktreeManager) listStashEntries(repoPath string) ([]StashEntry, error) {
	out, err := Run(repoPath, "stash", "list", "--format=%gd%x00%H%x00%gs")
	if err != nil {
		return nil, err
	}
	var entries []StashEntry
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x00", 3)
		if len(parts) < 3 {
			continue
		}
		entries = append(entries, StashEntry{
			Ref:     parts[0],
			Hash:    strings.TrimSpace(parts[1]),
			Subject: parts[2],
		})
	}
	return entries, nil
}

// dropMatchingStashes drops matching entries by ref in reverse order so lower refs stay valid.
// It attempts every match and joins list or drop failures so refused cleanup is not reported as success.
func (wm *WorktreeManager) dropMatchingStashes(projectID string, filter func(subject string) bool) error {
	project, err := wm.store.Project(projectID)
	if err != nil {
		return fmt.Errorf("get project: %w", err)
	}
	entries, err := wm.listStashEntries(project.Path)
	if err != nil {
		return fmt.Errorf("stash list: %w", err)
	}
	var errs []error
	for i := len(entries) - 1; i >= 0; i-- {
		if filter(entries[i].Subject) {
			out, err := wm.gitRunInGitDir(project.Path, "stash", "drop", entries[i].Ref)
			if err != nil {
				errs = append(errs, fmt.Errorf("stash drop %s: %s: %w", entries[i].Ref, gitMessage(out, err), err))
			}
		}
	}
	return errors.Join(errs...)
}

// DropStashByHash drops the stash entry with this commit hash. An entry not in the list is treated as already
// gone and returns nil — never a fallback to stash@{0}, which, once MIKE's entry has vanished, is somebody
// else's state. The caller holds the project stash mutex — see PushStash().
func (wm *WorktreeManager) DropStashByHash(repoPath, hash string) error {
	if hash == "" {
		return nil
	}
	hash = strings.TrimSpace(hash)
	entries, err := wm.listStashEntries(repoPath)
	if err != nil {
		return fmt.Errorf("stash list: %w", err)
	}
	for _, e := range entries {
		if e.Hash == hash || strings.HasPrefix(e.Hash, hash) {
			out, err := wm.gitRunInGitDir(repoPath, "stash", "drop", e.Ref)
			if err != nil {
				return fmt.Errorf("stash drop %s: %s: %w", e.Ref, gitMessage(out, err), err)
			}
			return nil
		}
	}
	return nil
}

// NewestStashHashForMessage returns the hash of the newest entry whose reflog subject carries label, for restores
// that happen in code that never saw the push; a label embeds the task ID. It is weaker than a hash — a caller
// still holding one uses PopStashByHash().
func (wm *WorktreeManager) NewestStashHashForMessage(dir, label string) (string, bool, error) {
	if label == "" {
		return "", false, nil
	}
	entries, err := wm.listStashEntries(dir)
	if err != nil {
		return "", false, err
	}
	for _, e := range entries { // newest first
		if strings.Contains(e.Subject, label) {
			return e.Hash, true, nil
		}
	}
	return "", false, nil
}

// StashMessageForSyncMerge returns the stash label for a sync merge.
func StashMessageForSyncMerge(taskID string) string {
	return stashMessageWithPrefix(stashLabelSyncMerge, taskID)
}

// StashMessageForAutoMerge returns the stash label for an automatic merge.
func StashMessageForAutoMerge(taskID string) string {
	return stashMessageWithPrefix(stashLabelAutoMerge, taskID)
}

// DropStashEntriesForBranch drops the stash entries naming this branch. It drops by commit hash, because a
// position names a different entry as soon as anything pushes.
func (wm *WorktreeManager) DropStashEntriesForBranch(projectID string, branchName string) error {
	defer wm.LockProjectStash(projectID)()
	branchMarker := " " + branchName + ":"
	return wm.dropMatchingStashes(projectID, func(subject string) bool {
		return strings.Contains(subject, branchMarker)
	})
}

// Stash message label prefixes MIKE writes.
const (
	stashLabelSwitch = "mike-switch-"
	stashLabelFork   = "mike-fork-"
	// A checkpoint is a snapshot pinned under a ref (snapshots.go), so no write path puts this
	// prefix on a stash; the deletion sweep still needs it to recognise a subject as MIKE's own.
	stashLabelCheckpoint = "mike-checkpoint-"
	stashLabelSyncMerge  = "mike-sync-merge-"
	stashLabelAutoMerge  = "mike-auto-merge-"
)

// kanbanLabelPrefixes is every prefix in the group above, which is how a subject is recognised as
// MIKE's own.
var kanbanLabelPrefixes = []string{
	stashLabelSwitch,
	stashLabelFork,
	stashLabelCheckpoint,
	stashLabelSyncMerge,
	stashLabelAutoMerge,
}

// hasKanbanLabel reports whether the subject carries any prefix from kanbanLabelPrefixes, whatever task
// it names.
func hasKanbanLabel(subject string) bool { return matchKanbanTaskID(subject, "") }

// matchKanbanTaskID reports whether the subject is MIKE's stash label for taskID.
func matchKanbanTaskID(subject, taskID string) bool {
	for _, p := range kanbanLabelPrefixes {
		if strings.Contains(subject, p+taskID) {
			return true
		}
	}
	return false
}

// DropStashEntriesForTask drops the MIKE-labelled stash entries naming this task. It drops by commit
// hash, because a position names a different entry as soon as another worktree pushes.
func (wm *WorktreeManager) DropStashEntriesForTask(projectID, taskID string) error {
	defer wm.LockProjectStash(projectID)()
	return wm.dropMatchingStashes(projectID, func(subject string) bool {
		return matchKanbanTaskID(subject, taskID)
	})
}

// StashEntry is one entry of `git stash list`.
type StashEntry struct {
	Ref     string // stash@{N}
	Hash    string // commit hash
	Subject string // reflog subject
}

// stashHashSet snapshots the stash list as a set of commit hashes, so a later list can be diffed against
// it to find what a push added.
func (wm *WorktreeManager) stashHashSet(repoPath string) (map[string]bool, error) {
	entries, err := wm.listStashEntries(repoPath)
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(entries))
	for _, e := range entries {
		set[e.Hash] = true
	}
	return set, nil
}

// RestoreStashForTask restores the stash entry pushed under label (a StashMessageFor* value), if one is
// on the stack; found reports whether anything of ours was there. It exists so no caller reaches for
// `git stash pop`, which ignores who pushed it. The caller holds the project's stash mutex — see
// PushStash().
func (wm *WorktreeManager) RestoreStashForTask(dir, label string) (bool, error) {
	hash, found, err := wm.NewestStashHashForMessage(dir, label)
	if err != nil || !found {
		return false, err
	}
	return wm.PopStashByHash(dir, hash)
}

// DropStashForTask discards the stash entry pushed under label (a StashMessageFor* value), if present:
// the conflict-resolution path discards stashed pre-sync work instead of re-applying it, because that
// work is committed by then. The caller holds the project's stash mutex — see PushStash().
func (wm *WorktreeManager) DropStashForTask(dir, label string) (bool, error) {
	hash, found, err := wm.NewestStashHashForMessage(dir, label)
	if err != nil || !found {
		return false, err
	}
	return true, wm.DropStashByHash(dir, hash)
}

// maxStashMessage is the length every stash message is cut to.
const maxStashMessage = 50

// stashMessageWithPrefix builds a stash message from a prefix and a task ID, cut to maxStashMessage.
func stashMessageWithPrefix(prefix, taskID string) string {
	msg := prefix + taskID
	if len(msg) > maxStashMessage {
		msg = msg[:maxStashMessage]
	}
	return msg
}

// StashMessageForSwitch returns the stash label for a thread switch.
func StashMessageForSwitch(taskID string) string {
	return stashMessageWithPrefix(stashLabelSwitch, taskID)
}

// StashMessageForFork returns the stash label for a thread fork.
func StashMessageForFork(taskID string) string {
	return stashMessageWithPrefix(stashLabelFork, taskID)
}
