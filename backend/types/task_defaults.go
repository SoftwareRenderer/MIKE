package types

// ApplyTaskCreationDefaults sets auto_commit, auto_merge and subtasks_auto_merge on a new task
// from the config defaults and, when a parent is given, from that parent. The order is config
// defaults, then parent inheritance, then the prerequisite guard: a task that auto-merges also
// auto-commits.
//
// A field named in skipFields is not overwritten, which is how a caller keeps the value the client
// sent. A nil skipFields applies every default.
func ApplyTaskCreationDefaults(task *Task, cfg *Config, parent *Task, skipFields map[string]struct{}) {
	if cfg != nil {
		if cfg.DefaultAutoCommit != nil {
			if skipFields == nil || !hasSkipField(skipFields, "auto_commit") {
				task.AutoCommit = *cfg.DefaultAutoCommit
			}
		}
		if cfg.DefaultAutoMerge != nil {
			if skipFields == nil || !hasSkipField(skipFields, "auto_merge") {
				task.AutoMerge = *cfg.DefaultAutoMerge
			}
		}
		if cfg.DefaultSubtasksAutoMerge != nil {
			if skipFields == nil || !hasSkipField(skipFields, "subtasks_auto_merge") {
				task.SubtasksAutoMerge = *cfg.DefaultSubtasksAutoMerge
			}
		}
	}

	if parent != nil {
		if skipFields == nil || !hasSkipField(skipFields, "auto_commit") {
			task.AutoCommit = parent.AutoCommit
		}
		if skipFields == nil || !hasSkipField(skipFields, "auto_merge") {
			task.AutoMerge = parent.SubtasksAutoMerge
		}
	}

	if task.AutoMerge {
		task.AutoCommit = true
	}
}

// ClearSubtaskBaseBranch enforces where a base branch may live: only a root task has one, because a
// task with a parent merges into that parent's branch. A base_ref left on a nested task would still
// be read as its merge target and as its diff baseline, and so would the commit pinned from it.
func ClearSubtaskBaseBranch(task *Task) {
	if task.ParentTaskID == "" {
		return
	}
	task.BaseRef = ""
	task.BaseCommit = ""
}

// SubtaskStatusFor is the status a new subtask gets from its parent's status.
//
// A started parent gets an in_progress child (callers pair it with ExecStateIdle, the "Pending"
// badge), so the card sits under its parent and not in Backlog — the column MoveTask refuses to
// move it into. Any other parent gets a backlog child. This only places the card; it never starts
// a run.
func SubtaskStatusFor(parent Status) Status {
	if parent == StatusInProgress {
		return StatusInProgress
	}
	return StatusBacklog
}

func hasSkipField(fields map[string]struct{}, name string) bool {
	_, ok := fields[name]
	return ok
}
