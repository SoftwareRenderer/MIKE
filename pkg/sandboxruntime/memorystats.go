package sandboxruntime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"mike/pkg/logging"
)

// MemoryUsageMB is one container's memory usage in whole megabytes — the unit every caller shows a human.
// The byte-to-MB conversion happens here and nowhere else.
type MemoryUsageMB struct {
	Known    bool   // false when nothing could be read: no container, no cgroup, or it stopped mid-poll
	Current  int64  // what the sandbox holds: its host heaps plus the guest's RAM, no page cache
	Limit    int64  // memory.max, 0 when unlimited or unknown
	Peak     int64  // high-water of Current since this container was first sampled
	OOMKills uint64 // oom_kill counter
}

// ChargeMB is what one container costs the memory budget: the memory it holds now, or its limit if
// that is larger. A container whose usage cannot be read is still charged its limit.
func ChargeMB(usage MemoryUsageMB, capMB int64) (heldMB, chargeMB int64) {
	if !usage.Known {
		return 0, capMB
	}
	charge := capMB
	if usage.Current > charge {
		charge = usage.Current
	}
	return usage.Current, charge
}

// MemoryUsage is the part of the memory tracker a sandbox manager calls: one container's usage, and
// dropping the cached path of one that is gone. Both managers take this shape, so the accounting rule they
// share has one definition and can be tested without podman.
type MemoryUsage interface {
	Usage(containerName string) MemoryUsageMB
	Forget(containerName string)
}

// noMemory answers "no data" for a manager with no tracker; a container is removed regardless.
type noMemory struct{}

func (noMemory) Usage(string) MemoryUsageMB { return MemoryUsageMB{} }
func (noMemory) Forget(string)              {}

// MemoryOrDefault answers the tracker to use: the one given, or noMemory when there is none.
func MemoryOrDefault(tracker MemoryUsage) MemoryUsage {
	if tracker == nil {
		return noMemory{}
	}
	return tracker
}

// ContainerCharge is one live container and the memory limit it was created with, in MB, or 0 when it is
// unlimited. A manager records the limit it created with rather than re-reading the configuration, which can
// change while the container runs.
type ContainerCharge struct {
	Name  string
	CapMB int64
}

// SumCharge is what a set of containers holds and what it costs the memory budget, each one priced
// by ChargeMB.
func SumCharge(mem MemoryUsage, containers []ContainerCharge) (heldMB, chargeMB int64) {
	for _, c := range containers {
		held, charge := ChargeMB(mem.Usage(c.Name), c.CapMB)
		heldMB += held
		chargeMB += charge
	}
	return heldMB, chargeMB
}

// MemoryTracker answers "how much memory is this container using" for the sandbox managers and the memory
// budget. A resolved cgroup directory is cached, and a read that fails drops it, so a path left behind by a
// stopped container is not read forever. The peak is a high-water mark MIKE keeps itself, because the
// kernel's memory.peak counts page cache and cannot be reset. Safe for concurrent use.
type MemoryTracker struct {
	// resolve finds a container's cgroup v2 directory; a field so the caching rules are
	// testable without podman.
	resolve func(name string) (string, error)

	mu   sync.Mutex
	dirs map[string]string // container name -> resolved cgroup directory
	peak map[string]int64  // container name -> high-water anon in bytes
}

// NewMemoryTracker returns a tracker backed by r.
func NewMemoryTracker(r *Runtime) *MemoryTracker {
	return &MemoryTracker{
		resolve: r.ContainerCgroupDir,
		dirs:    make(map[string]string),
		peak:    make(map[string]int64),
	}
}

// Usage answers the container's memory usage. An empty containerName, a nil tracker, or an unreadable
// cgroup all answer "no data" rather than an error.
func (t *MemoryTracker) Usage(containerName string) MemoryUsageMB {
	if t == nil || containerName == "" {
		return MemoryUsageMB{}
	}

	t.mu.Lock()
	dir := t.dirs[containerName]
	t.mu.Unlock()

	if dir == "" {
		resolved, err := t.resolve(containerName)
		if err != nil {
			return MemoryUsageMB{}
		}
		// The first resolver wins: caching a slower second resolve could pin a cgroup that already belonged
		// to a replaced container.
		t.mu.Lock()
		if existing := t.dirs[containerName]; existing != "" {
			dir = existing
		} else {
			t.dirs[containerName] = resolved
			dir = resolved
		}
		t.mu.Unlock()
	}

	mem, err := ReadCgroupMemory(dir)
	if err != nil {
		// The container stopped or was removed: drop the path so the next call resolves again instead of
		// reading a dead cgroup.
		t.Forget(containerName)
		return MemoryUsageMB{}
	}

	return MemoryUsageMB{
		Known:    true,
		Current:  mem.HeldBytes() >> 20,
		Limit:    mem.MaxBytes >> 20,
		Peak:     t.raisePeak(containerName, mem.HeldBytes()) >> 20,
		OOMKills: mem.OOMKills,
	}
}

// raisePeak records one sample. A container's high-water mark is never lowered by a later sample.
func (t *MemoryTracker) raisePeak(containerName string, anonBytes int64) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.peak == nil {
		t.peak = make(map[string]int64)
	}
	if anonBytes > t.peak[containerName] {
		t.peak[containerName] = anonBytes
	}
	return t.peak[containerName]
}

// Forget drops a container's cached directory and high-water mark, so that a name reused by a new container
// is resolved afresh. Safe on a nil tracker.
func (t *MemoryTracker) Forget(containerName string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	delete(t.dirs, containerName)
	delete(t.peak, containerName)
	t.mu.Unlock()
}

// cgroupRoot is the mount point of the cgroup v2 (unified) hierarchy.
const cgroupRoot = "/sys/fs/cgroup"

// parseUnifiedCgroupPath picks the cgroup v2 (unified hierarchy) path out of /proc/<pid>/cgroup content.
// On a cgroup v2 host that file holds a line of the form "0::<path>" (for example
// "0::/user.slice/.../libpod-conmon-<id>.scope"). A host with no unified line is pure cgroup v1 and is an
// error.
func parseUnifiedCgroupPath(contents string) (string, error) {
	for _, line := range strings.Split(contents, "\n") {
		line = strings.TrimSpace(line)
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			if path == "" {
				return "/", nil // process is in the cgroup root
			}
			return path, nil
		}
	}
	return "", errors.New("no cgroup v2 (unified) entry found")
}

// ContainerCgroupDir answers the host cgroup v2 directory of the container's init process, for example
// /sys/fs/cgroup/user.slice/.../libpod-conmon-<id>.scope. The container must be running.
func (r *Runtime) ContainerCgroupDir(name string) (string, error) {
	out, err := r.PodmanExec("inspect", "-f", "{{.State.Pid}}", name)
	if err != nil {
		return "", fmt.Errorf("inspect container %s: %w", name, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 0 {
		return "", fmt.Errorf("container %s is not running (pid %q)", name, strings.TrimSpace(string(out)))
	}
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		return "", fmt.Errorf("read cgroup for pid %d: %w", pid, err)
	}
	path, err := parseUnifiedCgroupPath(string(data))
	if err != nil {
		return "", fmt.Errorf("container %s: %w", name, err)
	}
	if !filepath.IsAbs(path) {
		path = "/" + path
	}
	return filepath.Join(cgroupRoot, filepath.Clean(path)), nil
}

// CgroupMemory holds memory statistics read from a cgroup v2 memory controller.
type CgroupMemory struct {
	AnonBytes  int64  // memory.stat "anon": host-side heaps of the processes in the cgroup
	ShmemBytes int64  // memory.stat "shmem": tmpfs, shared memory, and the RAM behind a gVisor guest
	MaxBytes   int64  // memory.max, 0 when unlimited or absent
	OOMKills   uint64 // memory.events oom_kill counter
}

// HeldBytes is the memory the sandbox holds. gVisor backs the guest's RAM with a file, so the memory a
// task allocates is charged to the cgroup as shmem rather than anon. The host's page cache is not held
// memory, because the kernel can reclaim it.
func (m CgroupMemory) HeldBytes() int64 { return m.AnonBytes + m.ShmemBytes }

// ReadCgroupMemory reads one container's memory controller files. A missing anon line is an error,
// because every caller's number depends on it; every other missing or unparsable value reads as zero.
func ReadCgroupMemory(dir string) (CgroupMemory, error) {
	var m CgroupMemory

	stat, err := os.ReadFile(filepath.Join(dir, "memory.stat"))
	if err != nil {
		return m, fmt.Errorf("read memory.stat: %w", err)
	}
	statContents := string(stat)
	if m.AnonBytes, err = cgroupStatValue(statContents, "anon"); err != nil {
		return m, err
	}
	if shmem, serr := cgroupStatValue(statContents, "shmem"); serr == nil {
		m.ShmemBytes = shmem
	}

	// An unlimited "max" and a missing file both read as 0, because callers only ask whether the
	// container is limited at all.
	if maxData, err := os.ReadFile(filepath.Join(dir, "memory.max")); err == nil {
		if s := strings.TrimSpace(string(maxData)); s != "max" {
			if v, verr := strconv.ParseInt(s, 10, 64); verr == nil {
				m.MaxBytes = v
			}
		}
	}

	if events, err := os.ReadFile(filepath.Join(dir, "memory.events")); err == nil {
		for _, line := range strings.Split(string(events), "\n") {
			if count, ok := strings.CutPrefix(strings.TrimSpace(line), "oom_kill "); ok {
				if n, nerr := strconv.ParseUint(strings.TrimSpace(count), 10, 64); nerr == nil {
					m.OOMKills = n
				}
				break
			}
		}
	}

	return m, nil
}

// cgroupStatValue reads one "<key> <bytes>" line from memory.stat. The key is matched with a
// trailing space so that "anon" cannot match the "anon_thp" line.
func cgroupStatValue(contents, key string) (int64, error) {
	for _, line := range strings.Split(contents, "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), key+" ")
		if !ok {
			continue
		}
		v, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse memory.stat %s: %w", key, err)
		}
		return v, nil
	}
	return 0, fmt.Errorf("memory.stat has no %s line", key)
}

// ApplyMemoryLimit enforces a hard memory limit on a running container by writing into its cgroup,
// because runsc — which needs --runtime-flag ignore-cgroups under rootless — ignores the OCI spec's
// linux.resources, so podman's --memory alone is never enforced.
//
// It writes memory.max = limitMB MiB and, best-effort, memory.swap.max = 0: with swap available the host
// reclaims the overshoot instead of OOM-killing, which would make the limit soft. On error the caller
// decides whether to fail open or closed.
func (r *Runtime) ApplyMemoryLimit(name string, limitMB int) error {
	dir, err := r.ContainerCgroupDir(name)
	if err != nil {
		return err
	}
	return applyMemoryLimitAt(dir, name, limitMB)
}

// applyMemoryLimitAt writes the cap into an already-resolved cgroup directory. It takes the directory
// so that the writes can be tested without a container.
func applyMemoryLimitAt(dir, name string, limitMB int) error {
	if limitMB <= 0 {
		return fmt.Errorf("memory limit must be positive, got %d", limitMB)
	}
	maxBytes := int64(limitMB) << 20
	// memory.high is set to "max", which disables it. A throttle cannot work here: the guest's memory
	// is unreclaimable while swap is off, so writing it stalls the guest and then kills it anyway. This
	// write also clears a value left by an older build.
	if err := os.WriteFile(filepath.Join(dir, "memory.high"), []byte("max"), 0); err != nil {
		logging.For(logging.Runtime).Warnf("%s: could not clear memory.high: %v", name, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte(strconv.FormatInt(maxBytes, 10)), 0); err != nil {
		return fmt.Errorf("set memory.max in %s: %w", dir, err)
	}

	if err := os.WriteFile(filepath.Join(dir, "memory.swap.max"), []byte("0"), 0); err != nil {
		// A host with no swap controller still enforces memory.max as a hard cap: there is no swap to
		// absorb the overshoot.
		logging.For(logging.Runtime).Warnf("%s: could not set memory.swap.max=0 (swap not isolated): %v", name, err)
	}
	return nil
}

// ClearMemoryLimit removes any memory limit from a running container by writing "max" into its cgroup. A
// caller that cannot clear it decides whether to keep the container's old limit or refuse the operation.
func (r *Runtime) ClearMemoryLimit(name string) error {
	dir, err := r.ContainerCgroupDir(name)
	if err != nil {
		return err
	}
	return clearCgroupMemoryLimit(dir)
}

// clearCgroupMemoryLimit writes "max" into the cgroup's memory.max, memory.high and memory.swap.max
// files, which removes any memory limit.
func clearCgroupMemoryLimit(dir string) error {
	if err := os.WriteFile(filepath.Join(dir, "memory.high"), []byte("max"), 0); err != nil {
		logging.For(logging.Runtime).Warnf("could not clear memory.high in %s: %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte("max"), 0); err != nil {
		return fmt.Errorf("clear memory.max in %s: %w", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.swap.max"), []byte("max"), 0); err != nil {
		logging.For(logging.Runtime).Warnf("could not set memory.swap.max=max in %s: %v", dir, err)
	}
	return nil
}
