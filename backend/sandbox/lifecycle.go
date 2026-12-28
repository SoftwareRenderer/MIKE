package sandbox

// The life of a container after it was created: what a stop takes, what stays running, and what
// leaving a project or a task behind must sweep.

import (
	"fmt"
	"time"

	"mike/pkg/logging"
)

// retainContainer keeps a task mapped to its container when `podman rm -f` fails. Stop drops the
// mapping first, so without this a later Stop finds nothing to remove, and the startup sweep skips
// running containers: the container survives until the server shuts down. The mapping is
// restored only while the task still names this container.
func (sm *SandboxManager) retainContainer(taskID, containerName string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if cur, tracked := sm.active[taskID]; !tracked || cur == containerName {
		sm.active[taskID] = containerName
	}
}

// Stop removes the sandbox container for a task.
func (sm *SandboxManager) Stop(taskID string) error {
	sm.mu.Lock()
	containerName, ok := sm.active[taskID]
	runID := sm.netRunID[taskID]
	if ok {
		delete(sm.active, taskID)
		delete(sm.capsMB, taskID)
	}
	client := sm.clients[taskID]
	if client != nil {
		delete(sm.clients, taskID)
	}
	ac := sm.agents[taskID]
	if ac != nil {
		delete(sm.agents, taskID)
	}
	delete(sm.livenessCache, taskID)
	sm.mu.Unlock()
	// stopNetRelay still needs the run ID to persist the final ledger. Do not let an older stop
	// delete the ID of a newer run that may already have replaced this one.
	defer func() {
		sm.mu.Lock()
		if sm.netRunID[taskID] == runID {
			if _, active := sm.active[taskID]; !active {
				delete(sm.netRunID, taskID)
			}
		}
		sm.mu.Unlock()
	}()
	if ok {
		sm.recordFinalPeak(taskID, containerName)
		sm.stopNetRelay(taskID, containerName)
	}

	// The bridge client is closed first: it holds the pipes the bridge reads.
	if client != nil {
		_ = client.Close()
	}
	if ac != nil && ac.cmd.Process != nil {
		_ = ac.stdin.Close()
		_ = ac.stdout.Close()
		_ = ac.cmd.Process.Kill()
		_ = ac.cmd.Wait()
	}

	if !ok {
		return nil // already stopped
	}

	err := sm.rt.RemoveContainer(containerName)
	if err != nil {
		logging.For(logging.Sandbox).With(logging.TaskID, taskID).Warnf("warning: failed to remove container: %v", err)
		sm.retainContainer(taskID, containerName)
		return fmt.Errorf("remove container: %w", err)
	}

	logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("removed container %s", containerName)
	return nil
}

// ContainerIsRunning reports whether the container is tracked in the active map and running in
// podman. A confirmed answer is cached for livenessTTL; an untracked or stopped container is false.
func (sm *SandboxManager) ContainerIsRunning(taskID string) bool {
	sm.mu.Lock()
	containerName, ok := sm.active[taskID]
	// A confirmation inside the TTL answers without asking podman.
	if ok {
		lastCheck := sm.livenessCache[taskID]
		if time.Since(lastCheck) < livenessTTL {
			sm.mu.Unlock()
			return true
		}
	}
	sm.mu.Unlock()

	if !ok {
		return false
	}

	running, err := sm.rt.IsRunning(containerName)
	if err != nil {
		running = false
	}

	sm.mu.Lock()
	if running {
		sm.livenessCache[taskID] = time.Now()
	} else {
		delete(sm.livenessCache, taskID)
	}
	sm.mu.Unlock()
	return running
}

// ActiveTaskIDs returns the IDs of every container this server session tracks: task IDs plus the
// project-level "proj:..." keys.
func (sm *SandboxManager) ActiveTaskIDs() []string {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	ids := make([]string, 0, len(sm.active))
	for id := range sm.active {
		ids = append(ids, id)
	}
	return ids
}

// StopProjectContainers stops every container a project owns: its task containers and the container
// held under ProjectKey. A sandbox settings change calls it, so the next use recreates each container
// with the new settings.
func (sm *SandboxManager) StopProjectContainers(projectID string, taskIDs []string) {
	for _, taskID := range taskIDs {
		_ = sm.Stop(taskID)
	}
	_ = sm.Stop(ProjectKey(projectID))
}

// Cleanup removes all active sandbox containers.
func (sm *SandboxManager) Cleanup() {
	sm.mu.Lock()
	tasks := make([]string, 0, len(sm.active))
	for taskID := range sm.active {
		tasks = append(tasks, taskID)
	}
	sm.mu.Unlock()

	for _, taskID := range tasks {
		_ = sm.Stop(taskID)
	}
}
