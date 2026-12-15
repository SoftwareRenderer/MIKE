package sandbox

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"mike/backend/testutil/sandboxcheck"
	"mike/backend/types"
	"mike/pkg/sandboxruntime"
)

// TestManagerAvailabilityComesFromTheSharedProbe: the manager's answer is the shared probe's answer,
// read once when the manager is built — which is why a task sandbox and an extension sandbox cannot
// disagree about whether this host runs gVisor. It is a setting rather than a container, so the test
// asks it with stub binaries on PATH and runs on every host.
func TestManagerAvailabilityComesFromTheSharedProbe(t *testing.T) {
	runscOK := "#!/bin/sh\necho 'runsc version test'\n"
	for _, tc := range []struct {
		name string
		bins map[string]string
		want bool
	}{
		{"nothing on PATH", nil, false},
		{"runsc that cannot answer --version", map[string]string{"runsc": "#!/bin/sh\nexit 1\n"}, false},
		{"runsc without podman", map[string]string{"runsc": runscOK}, false},
		{"runsc and podman", map[string]string{"runsc": runscOK, "podman": "#!/bin/sh\nexit 0\n"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := t.TempDir()
			for name, body := range tc.bins {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
					t.Fatalf("write stub %s: %v", name, err)
				}
			}
			t.Setenv("PATH", bin)

			if got := NewSandboxManager(sandboxruntime.Boot{}).IsAvailable(); got != tc.want {
				t.Errorf("IsAvailable() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestContainerIsRunningCachesItsLivenessAnswer: the cache exists because a status display polls, and
// an inspect per read is what it would otherwise cost. A fresh entry is the answer; an expired one
// asks podman again, and an answer that found no container is not left cached.
func TestContainerIsRunningCachesItsLivenessAnswer(t *testing.T) {
	newManager := func(key, container string, stamp time.Time) *SandboxManager {
		sm := &SandboxManager{
			active:        map[string]string{},
			mountPaths:    map[string]string{},
			agents:        map[string]*agentConn{},
			livenessCache: map[string]time.Time{},
			available:     true,
		}
		if key != "" {
			sm.active[key] = container
			sm.livenessCache[key] = stamp
		}
		return sm
	}

	// A key with no container behind it is answered without asking podman.
	if newManager("", "", time.Time{}).ContainerIsRunning("nonexistent") {
		t.Error("expected ContainerIsRunning to return false for unknown task")
	}

	for _, tc := range []struct {
		name    string
		key     string
		stamp   time.Time
		want    bool
		tracked bool
	}{
		{"a fresh entry is the answer, with no inspect", "task-cached", time.Now(), true, true},
		// The container does not exist, so the re-ask answers false and clears the entry.
		{"an expired entry asks again", "task-expired", time.Now().Add(-10 * time.Minute), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := newManager(tc.key, "sandbox-"+tc.key, tc.stamp)
			if got := sm.ContainerIsRunning(tc.key); got != tc.want {
				t.Errorf("ContainerIsRunning(%q) = %v, want %v", tc.key, got, tc.want)
			}
			_, cached := sm.livenessCache[tc.key]
			if cached != tc.tracked {
				t.Errorf("liveness cache entry present = %v, want %v", cached, tc.tracked)
			}
		})
	}

	// Stop invalidates what it stopped.
	sm := newManager("task-stopped", "sandbox-task-stopped", time.Now())
	_ = sm.Stop("task-stopped")
	if _, cached := sm.livenessCache["task-stopped"]; cached {
		t.Error("expected liveness cache to be invalidated by Stop")
	}
}

// TestGetMemoryStats holds live memory sampling from the container's cgroup: a running container reports
// usage and the applied limit, and an untracked task reports not-running.
func TestGetMemoryStats(t *testing.T) {
	sm := NewSandboxManager(bootWithBridge(t))
	sandboxcheck.Require(t, BaseImage)

	dir := taskWorktreeDir(t)
	taskID := "test-memstats-task"

	// A cap above the 64MB the test holds plus the sandbox's own ~23MB, so the allocation is never
	// truncated before the reading below. It is also what the memory budget charges this container, so
	// a wider cap would only cost more. TestMemoryLimitEnforced is the one that asserts the kill.
	if _, err := sm.Create(taskID, dir, &types.Project{Name: "test-proj"}, SandboxOpts{MemoryLimit: 192}); err != nil {
		t.Fatalf("create sandbox with memory limit: %v", err)
	}
	t.Cleanup(func() {
		_ = sm.Stop(taskID)
	})

	// Untracked task reports not-running.
	if stats := sm.GetMemoryStats("no-such-task"); stats.Running {
		t.Error("expected not-running for untracked task")
	}

	// Background hog: hold a 64MB string for 30s, built by one command substitution so that it does
	// not grow past what it asks for the way a doubling loop does.
	const hog = `( x=$(head -c 67108864 /dev/zero | tr "\0" a); sleep 30 ) & echo hog-started`
	out, err := sm.Exec(taskID, hog)
	if err != nil {
		t.Fatalf("start background memhog: %v (%s)", err, out)
	}

	// Wait for the allocation to show up in memory.current.
	var stats *types.SandboxMemoryStats
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		stats = sm.GetMemoryStats(taskID)
		if stats.Running && stats.CurrentMB >= 60 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if stats == nil || !stats.Running {
		t.Fatalf("expected running container, got %+v", stats)
	}
	if stats.LimitMB != 192 {
		t.Errorf("LimitMB = %d, want the 192 the container was created with", stats.LimitMB)
	}
	if stats.CurrentMB < 60 {
		t.Errorf("CurrentMB = %d, want >= 60 (the hog holds a 64MB string)", stats.CurrentMB)
	}

	// After Stop the task is untracked → not-running, and the peak has been handed off with the
	// cgroup it was read from.
	var reported []int64
	sm.SetMemoryPeakSink(func(_ string, peakMB int64, _ int64) { reported = append(reported, peakMB) })
	if err := sm.Stop(taskID); err != nil {
		t.Fatalf("stop sandbox: %v", err)
	}
	if stats := sm.GetMemoryStats(taskID); stats.Running {
		t.Error("expected not-running after Stop")
	}
	if len(reported) != 1 || reported[0] < 60 {
		t.Errorf("peak reported at teardown = %v, want one reading of >= 60 MB — without it the sandbox panel has no memory number once the task leaves In Progress", reported)
	}
}
