package term

// One terminal's life: what attaching to it accepts, and what its exit does to the container it ran in.

import (
	"testing"
	"time"

	"mike/backend/types"
)

func TestTaskTerminalDoesNotStopContainerOnExit(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	projID := "test-proj-no-stop"
	proj := &types.Project{
		ID:             projID,
		Name:           "Test Project",
		Path:           dir,
		SandboxEnabled: true,
	}
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	taskID := "test-task-no-stop"

	sess, err := tm.getOrCreate(taskID, taskID, dir, projID)
	if err != nil {
		t.Fatalf("getOrCreate: %v", err)
	}

	// Closing the PTY stands in for the shell exiting.
	sess.mu.Lock()
	if sess.shell != nil {
		sess.shell.Ptmx.Close()
		sess.shell.Cmd.Process.Kill()
		sess.shell.Cmd.Wait()
	} else {
		sess.ptmx.Close()
		sess.cmd.Process.Kill()
		sess.cmd.Wait()
	}
	sess.mu.Unlock()

	// The delay lets onExit finish: removal happens before the Stop decision.
	done := make(chan struct{})
	go func() {
		for {
			tm.mu.RLock()
			_, ok := tm.sessions[taskID]
			tm.mu.RUnlock()
			if !ok {
				time.Sleep(100 * time.Millisecond)
				close(done)
				return
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for session to be removed")
	}

	// The task executor owns a task container's lifecycle, not the terminal.
	if mock.wasStopped(taskID) {
		t.Error("expected Stop to NOT be called for task-level terminal session")
	}
}

// TestAttachRefusesAClosingSession: getOrCreate can hand out a session that is already closing. A client
// registered with it would hear nothing, and its connection map is the one the exit path drops.
func TestAttachRefusesAClosingSession(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	projID := "test-proj-attach"
	if err := s.CreateProject(&types.Project{ID: projID, Name: "Attach", Path: dir, SandboxEnabled: true}); err != nil {
		t.Fatalf("create project: %v", err)
	}

	sess, err := tm.getOrCreate("attach-task", "attach-task", dir, projID)
	if err != nil {
		t.Fatalf("getOrCreate: %v", err)
	}

	if live, _ := sess.attach(newTestConn(t)); !live {
		t.Fatal("a live session refused its first connection")
	}

	sess.close()

	live, backlog := sess.attach(newTestConn(t))
	if live {
		t.Fatal("a closing session accepted a new connection")
	}
	if backlog != nil {
		t.Fatalf("a closing session handed back %d buffered frames", len(backlog))
	}

	// The maps stay usable: a client leaving a closed session is routine.
	sess.removeConnSize(newTestConn(t))
}
