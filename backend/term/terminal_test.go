package term

import (
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"mike/backend/types"
)

// A sandbox terminal must not open on a missing image: the reader would get an empty shell whose every
// command fails, so the failure is reported instead.
func TestTerminalReportsImageFailure(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	imageErr := errors.New("project Dockerfile /srv/Dockerfile is not readable: no such file or directory")
	mock.imageErr = imageErr
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	proj := &types.Project{ID: "test-proj-image", Name: "Image Project", Path: dir, SandboxEnabled: true}
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	sessionKey := "proj:" + proj.ID
	sess, err := tm.getOrCreate(sessionKey, sessionKey, dir, proj.ID)
	if err == nil {
		t.Fatal("getOrCreate must fail when the project's sandbox image cannot be prepared")
	}
	if sess != nil {
		t.Error("no session may be returned when the image failed")
	}
	if !strings.Contains(err.Error(), "not readable") {
		t.Errorf("error = %v, want it to carry the image failure for the user", err)
	}
	if mock.ensureCalls != 1 {
		t.Errorf("EnsureImageForProject called %d times, want 1", mock.ensureCalls)
	}
	mock.mu.Lock()
	shells := len(mock.shells)
	mock.mu.Unlock()
	if shells != 0 {
		t.Errorf("StartShell was attempted %d times despite the image failure", shells)
	}

	tm.mu.RLock()
	_, registered := tm.sessions[sessionKey]
	tm.mu.RUnlock()
	if registered {
		t.Error("no session may be registered when the image failed")
	}
}

func TestProjectTerminalStopsContainerOnExit(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	projID := "test-proj-stop"
	proj := &types.Project{
		ID:             projID,
		Name:           "Test Project",
		Path:           dir,
		SandboxEnabled: true,
	}
	if err := s.CreateProject(proj); err != nil {
		t.Fatalf("create project: %v", err)
	}

	sessionKey := "proj:" + projID
	sess, err := tm.getOrCreate(sessionKey, sessionKey, dir, projID)
	if err != nil {
		t.Fatalf("getOrCreate: %v", err)
	}

	tm.mu.RLock()
	_, ok := tm.sessions[sessionKey]
	tm.mu.RUnlock()
	if !ok {
		t.Fatal("session should exist after creation")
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

	// Both the session removal and the Stop() call are waited for: they happen in sequence inside
	// onExit, and reading only one of them races the other.
	done := make(chan struct{})
	go func() {
		for {
			tm.mu.RLock()
			_, ok := tm.sessions[sessionKey]
			tm.mu.RUnlock()
			if !ok && mock.wasStopped(sessionKey) {
				close(done)
				return
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for session removal and container stop")
	}
}

// TestTerminalManagerClose: after Close both the session registry and the child processes are gone, so
// shutdown does not leave host shells running.
func TestTerminalManagerClose(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	tm := NewTerminalManager(s, cs, newMockSandbox(t), nil, dangerZoneForTest)
	projID := "close-proj"
	if err := s.CreateProject(&types.Project{ID: projID, Name: "Close Project", Path: dir}); err != nil {
		t.Fatalf("create project: %v", err)
	}

	taskIDs := []string{"close-task-1", "close-task-2"}
	pids := make([]int, 0, len(taskIDs))
	for _, taskID := range taskIDs {
		sess, err := tm.getOrCreate(taskID, taskID, dir, projID)
		if err != nil {
			t.Fatalf("getOrCreate %s: %v", taskID, err)
		}
		if sess.cmd == nil || sess.cmd.Process == nil {
			t.Fatalf("session %s has no host process to kill", taskID)
		}
		pids = append(pids, sess.cmd.Process.Pid)
	}
	for _, taskID := range taskIDs {
		if !tm.HasSession(taskID) {
			t.Fatalf("session %s is not registered before Close", taskID)
		}
	}

	tm.Close()

	for _, taskID := range taskIDs {
		if tm.HasSession(taskID) {
			t.Errorf("session %s is still registered after Close", taskID)
		}
	}
	// A killed-but-unwaited process is still a live process to anything that looks, and readLoop is what
	// reaps it, so this polls for a moment instead of asserting immediately.
	deadline := time.Now().Add(3 * time.Second)
	for _, pid := range pids {
		for {
			proc, err := os.FindProcess(pid)
			if err != nil {
				break // reaped
			}
			if err := proc.Signal(syscall.Signal(0)); err != nil { // signal 0 probes, it does not kill
				break
			}
			if time.Now().After(deadline) {
				t.Errorf("pid %d is still alive after Close — the shell outlived the shutdown", pid)
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	// Shutdown calls Close twice: the signal path and then the deferred cleanup.
	tm.Close()
}

// A session with nobody connected still holds its container: a closed tab is not permission to kill the
// process inside it.
func TestHasSessionHoldsAClosedTerminal(t *testing.T) {
	dir := t.TempDir()
	s, cs := newTestConfigStore(t)
	mock := newMockSandbox(t)
	tm := NewTerminalManager(s, cs, mock, nil, dangerZoneForTest)

	const projID = "test-proj-hold"
	if err := s.CreateProject(&types.Project{
		ID: projID, Name: "Hold Project", Path: dir, SandboxEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	key := "proj:" + projID
	if _, err := tm.getOrCreate(key, key, dir, projID); err != nil {
		t.Fatalf("getOrCreate: %v", err)
	}

	if !tm.HasSession(key) {
		t.Error("a session with no connected client must still report itself")
	}
	if tm.HasSession("task-nobody") {
		t.Error("a key with no session must report nothing")
	}

	tm.RemoveSession(key)
	if tm.HasSession(key) {
		t.Error("a removed session stops holding the container")
	}
}
