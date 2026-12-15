package stream

// The storage figures the server pushes: the filesystem reading to every connection, and one project's
// task-space figure to the connections holding that project. Neither is asked for — there is no route for
// either — and the tree walk behind a figure never runs while a frame is built (docs/api-contract.md → The
// filesystem reading is pushed, never asked for).

import (
	"time"

	"mike/backend/fsutil"
	"mike/backend/git"
	"mike/backend/types"
)

// SetStorageProbe registers the reading storageUsageFrame carries. An unwired probe and ok=false both
// mean no reading.
func (asm *AppStreamManager) SetStorageProbe(probe func() (fsutil.DiskUsage, bool)) {
	asm.mu.Lock()
	asm.storageProbe = probe
	asm.mu.Unlock()
}

// defaultTaskSpaceTTL is how long one project's task figure stays worth sending before its tree is
// walked again. A figure changes only when one of that project's worktrees is created or removed, and
// each of those moments pushes a reading of its own.
const defaultTaskSpaceTTL = 60 * time.Second

// SetTaskSpaceProbe registers the measurement a project's task figure is built from and clears what was
// cached. Like SetStorageProbe it is wired before any connection exists.
func (asm *AppStreamManager) SetTaskSpaceProbe(probe func(projectID string) (git.TaskWorktreeUsage, bool)) {
	asm.mu.Lock()
	asm.taskSpaceProbe = probe
	asm.taskSpace = make(map[string]*git.TaskWorktreeUsage)
	asm.taskSpaceAt = make(map[string]time.Time)
	asm.taskSpaceBusy = make(map[string]bool)
	asm.mu.Unlock()
}

// taskSpaceFigure returns the figure a project's frame is built with: the measurement last taken for that
// project, with a fresh walk started once its last attempt is older than the budget. A walk that fails leaves
// the previous figure in place.
func (asm *AppStreamManager) taskSpaceFigure(projectID string) *git.TaskWorktreeUsage {
	asm.mu.Lock()
	defer asm.mu.Unlock()
	if asm.taskSpaceProbe != nil && !asm.taskSpaceBusy[projectID] &&
		time.Since(asm.taskSpaceAt[projectID]) > defaultTaskSpaceTTL {
		asm.taskSpaceBusy[projectID] = true
		// The latch above admits one walk per project, and that walk's goroutine ends when the probe
		// returns: it holds no lock and is waited on by nobody.
		go asm.refreshTaskSpace(projectID, asm.taskSpaceProbe)
	}
	return asm.taskSpace[projectID]
}

// refreshTaskSpace takes one project's measurement and, when it succeeded, pushes that project's
// reading again: the frame that started this walk carried the older figure.
func (asm *AppStreamManager) refreshTaskSpace(projectID string, probe func(string) (git.TaskWorktreeUsage, bool)) {
	space, ok := probe(projectID)

	asm.mu.Lock()
	delete(asm.taskSpaceBusy, projectID)
	wanted := len(asm.subscribers(projectSubs, projectID)) > 0
	if wanted {
		// The stamp moves even when the walk failed, so a tree that cannot be priced is asked about
		// once per budget rather than once per frame.
		asm.taskSpaceAt[projectID] = time.Now()
		if ok {
			// A frame builds its numbers from this figure after the lock is released, so a published
			// figure is never written again.
			asm.taskSpace[projectID] = &space
		}
	} else {
		// The board closed during this walk. The stamp goes with the figure, so a reader that arrives later
		// starts a walk instead of trusting a figure that never existed.
		delete(asm.taskSpace, projectID)
		delete(asm.taskSpaceAt, projectID)
	}
	asm.mu.Unlock()

	if wanted && ok {
		asm.broadcastProjectTaskSpace(projectID)
	}
}

// forgetTaskSpace drops a project's cached figure once no connection holds the project. That keeps the walk
// to the projects a browser reads, and makes a reopened board measure again from nothing. The walk's latch
// belongs to the goroutine that set it, so a board reopened during a walk is served by the walk already
// running rather than by a second one.
func (asm *AppStreamManager) forgetTaskSpace(projectID string) {
	asm.mu.Lock()
	defer asm.mu.Unlock()
	delete(asm.taskSpace, projectID)
	delete(asm.taskSpaceAt, projectID)
}

// storageUsageFrame builds the storage_usage frame from the filesystem reading, or nil when there is
// none. The client divides by total_bytes, so a zero total sends nothing.
func (asm *AppStreamManager) storageUsageFrame() *outboundFrame {
	asm.mu.RLock()
	probe := asm.storageProbe
	asm.mu.RUnlock()
	if probe == nil {
		return nil
	}
	usage, ok := probe()
	if !ok || usage.TotalBytes == 0 {
		return nil
	}
	payload := map[string]any{
		"total_bytes": usage.TotalBytes,
		"avail_bytes": usage.AvailBytes,
	}
	out, err := outboundFrameOf(appFrame(types.WSTypeStorageUsage, payload))
	if err != nil {
		return nil
	}
	return out
}

// projectTaskSpaceFrame builds the frame carrying one project's task figure, or nil when that project was
// never measured. A frame of zeroes would read as a board with no tasks.
func (asm *AppStreamManager) projectTaskSpaceFrame(projectID string) *outboundFrame {
	space := asm.taskSpaceFigure(projectID)
	if space == nil {
		return nil
	}
	out, err := outboundFrameOf(appFrame(types.WSTypeStorageUsage, map[string]any{
		"project_id":  projectID,
		"tasks_bytes": space.Bytes,
		"tasks_count": space.Worktrees,
	}))
	if err != nil {
		return nil
	}
	return out
}

// broadcastProjectTaskSpace pushes one project's task figure to the connections holding that project. A
// browser reading another project never receives it.
func (asm *AppStreamManager) broadcastProjectTaskSpace(projectID string) {
	asm.mu.RLock()
	targets := asm.subscribers(projectSubs, projectID)
	asm.mu.RUnlock()
	if len(targets) == 0 {
		return
	}
	frame := asm.projectTaskSpaceFrame(projectID)
	if frame == nil {
		return
	}
	asm.deliver(targets, frame.data, frame.bucket)
}

// broadcastStorageUsage pushes the filesystem reading to every client; a push one client missed is covered by
// the next. docs/api-contract.md → The filesystem reading is pushed
func (asm *AppStreamManager) broadcastStorageUsage() {
	frame := asm.storageUsageFrame()
	if frame != nil {
		asm.BroadcastAll(frame.data, frame.bucket)
	}
}
