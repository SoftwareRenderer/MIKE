package sandboxruntime

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

const mbBytes = int64(1024 * 1024)

// trackerWith returns a tracker whose resolver hands out dir for every name, plus a
// counter of how often it was asked.
func trackerWith(t *testing.T, dir string) (*MemoryTracker, func() int) {
	t.Helper()
	calls := 0
	tr := &MemoryTracker{
		resolve: func(string) (string, error) {
			calls++
			return dir, nil
		},
		dirs: make(map[string]string),
		peak: make(map[string]int64),
	}
	return tr, func() int { return calls }
}

func cgroupDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

// statFile renders a memory.stat file with the lines the reader uses.
func statFile(anonMB, shmemMB, hostCacheMB int64) string {
	return "anon " + mbString(anonMB*mbBytes) +
		"file " + mbString((shmemMB+hostCacheMB)*mbBytes) +
		"shmem " + mbString(shmemMB*mbBytes) +
		"kernel " + mbString(4*mbBytes) + "\nslab_reclaimable " + mbString(2*mbBytes) + "\n"
}

// TestMemoryTrackerUsage_ConvertsToMB: a caller sees whole MB, never bytes. Parsing is
// TestReadCgroupMemory's job, so the fixtures say MB and only the files hold bytes.
func TestMemoryTrackerUsage_ConvertsToMB(t *testing.T) {
	dir := cgroupDir(t, map[string]string{
		"memory.stat":   statFile(40, 60, 900),
		"memory.max":    mbString(512 * mbBytes),
		"memory.events": "high 0\nmax 1\nlow 0\noom 0\noom_kill 3\n",
	})

	tr, _ := trackerWith(t, dir)
	got := tr.Usage("kanban-ext-1")

	want := MemoryUsageMB{Known: true, Current: 100, Limit: 512, Peak: 100, OOMKills: 3}
	if got != want {
		t.Errorf("Usage() = %+v, want %+v", got, want)
	}
}

// mbString renders a byte count the way a cgroup file holds it: decimal, newline
// terminated.
func mbString(bytes int64) string {
	return strconv.FormatInt(bytes, 10) + "\n"
}

// TestMemoryTrackerPeak_CountsGuestRAMNotHostCache checks that memory allocated inside the guest
// raises the peak, and that the page cache left behind by a file the container wrote does not.
func TestMemoryTrackerPeak_CountsGuestRAMNotHostCache(t *testing.T) {
	dir := cgroupDir(t, map[string]string{"memory.stat": statFile(17, 0, 0)})
	tr, _ := trackerWith(t, dir)

	if got := tr.Usage("c"); got.Peak != 17 {
		t.Fatalf("first Peak = %d, want 17 (the sentry's own heap)", got.Peak)
	}

	// The task's processes allocate 200 MB inside the guest.
	writeFile(t, dir, "memory.stat", statFile(17, 200, 0))
	if got := tr.Usage("c"); got.Current != 217 || got.Peak != 217 {
		t.Errorf("after a 200 MB guest allocation Usage() = %+v, want Current and Peak 217", got)
	}

	// It then writes a 250 MB file: the host caches those pages against this cgroup.
	writeFile(t, dir, "memory.stat", statFile(17, 200, 250))
	if got := tr.Usage("c"); got.Current != 217 || got.Peak != 217 {
		t.Errorf("after the write Usage() = %+v, want 217 — page cache is not memory the task holds", got)
	}

	// The guest frees its memory, but the high-water mark stays where it was.
	writeFile(t, dir, "memory.stat", statFile(17, 0, 0))
	if got := tr.Usage("c"); got.Current != 17 {
		t.Errorf("Current = %d after the guest freed, want 17", got.Current)
	}
	if got := tr.Usage("c"); got.Peak != 217 {
		t.Errorf("Peak = %d, want 217: a high-water is not lowered by a smaller sample", got.Peak)
	}
}

// TestMemoryTrackerPeak_PerContainer checks that one container's high-water mark is not charged
// to another.
func TestMemoryTrackerPeak_PerContainer(t *testing.T) {
	dir := cgroupDir(t, map[string]string{"memory.stat": statFile(17, 283, 0)})
	tr, _ := trackerWith(t, dir)

	if got := tr.Usage("big-task"); got.Peak != 300 {
		t.Fatalf("big-task Peak = %d, want 300", got.Peak)
	}
	writeFile(t, dir, "memory.stat", statFile(17, 3, 0))
	if got := tr.Usage("small-task"); got.Peak != 20 {
		t.Errorf("small-task Peak = %d, want 20 (the peak is per container)", got.Peak)
	}
	if got := tr.Usage("big-task"); got.Peak != 300 {
		t.Errorf("big-task Peak = %d on re-read, want 300", got.Peak)
	}
}

// TestMemoryTrackerForget_DropsPeak checks that a container reusing a name starts from a zero peak.
func TestMemoryTrackerForget_DropsPeak(t *testing.T) {
	dir := cgroupDir(t, map[string]string{"memory.stat": statFile(17, 683, 0)})
	tr, _ := trackerWith(t, dir)

	if got := tr.Usage("c"); got.Peak != 700 {
		t.Fatalf("Peak = %d, want 700", got.Peak)
	}
	tr.Forget("c")
	writeFile(t, dir, "memory.stat", statFile(17, 13, 0))
	if got := tr.Usage("c"); got.Peak != 30 {
		t.Errorf("Peak = %d after Forget, want 30 (the old run's peak went with it)", got.Peak)
	}
}

// TestMemoryTrackerUsage_UnlimitedLimitHasNoNumber: "max" is not a number, so a
// caller must be able to tell "no enforced limit" from a limit of 0 MB.
func TestMemoryTrackerUsage_UnlimitedLimitHasNoNumber(t *testing.T) {
	dir := cgroupDir(t, map[string]string{
		"memory.stat": statFile(4, 0, 0),
		"memory.max":  "max\n",
	})

	tr, _ := trackerWith(t, dir)
	got := tr.Usage("c")
	if !got.Known || got.Current != 4 || got.Limit != 0 {
		t.Errorf("Usage() = %+v, want Known with Current=4 and no limit", got)
	}
}

// TestMemoryTrackerUsage_ResolvesDirectoryOnce: resolving costs a podman inspect plus a
// /proc read, and status displays poll.
func TestMemoryTrackerUsage_ResolvesDirectoryOnce(t *testing.T) {
	dir := cgroupDir(t, map[string]string{"memory.stat": statFile(1, 0, 0)})
	tr, calls := trackerWith(t, dir)

	for i := 0; i < 5; i++ {
		if got := tr.Usage("busy-container"); !got.Known {
			t.Fatalf("call %d: Usage() reported no data", i)
		}
	}
	if n := calls(); n != 1 {
		t.Errorf("resolver called %d times, want 1 (the directory is cached)", n)
	}
}

// TestMemoryTrackerUsage_DroppedWhenCgroupVanishes: keeping the path of a stopped
// container makes every later poll read a dead directory.
func TestMemoryTrackerUsage_DroppedWhenCgroupVanishes(t *testing.T) {
	dir := cgroupDir(t, map[string]string{"memory.stat": statFile(1, 0, 0)})
	tr, calls := trackerWith(t, dir)

	if got := tr.Usage("c"); !got.Known {
		t.Fatal("first Usage() reported no data for a live cgroup")
	}
	// The container stops: the directory loses its controller files.
	if err := os.Remove(filepath.Join(dir, "memory.stat")); err != nil {
		t.Fatalf("remove memory.stat: %v", err)
	}
	if got := tr.Usage("c"); got.Known {
		t.Error("Usage() reported data after the cgroup went away")
	}
	if n := calls(); n != 1 {
		t.Fatalf("resolver calls = %d after the failed read, want the cache already dropped", n)
	}

	// And the next call goes back to asking, rather than reusing the dead path.
	tr.Usage("c")
	if n := calls(); n != 2 {
		t.Errorf("resolver calls = %d, want 2 (a failed read must invalidate the cache)", n)
	}
}

// TestMemoryTrackerForget: a stopped container's name can come back as a different
// container, whose cgroup directory is elsewhere.
func TestMemoryTrackerForget(t *testing.T) {
	dir := cgroupDir(t, map[string]string{"memory.stat": statFile(1, 0, 0)})
	tr, calls := trackerWith(t, dir)

	tr.Usage("c")
	tr.Forget("c")
	tr.Usage("c")

	if n := calls(); n != 2 {
		t.Errorf("resolver calls = %d after Forget, want 2", n)
	}
}

// TestMemoryTrackerUsage_NoContainer: a key with no container behind it is no data, and
// must not resolve.
func TestMemoryTrackerUsage_NoContainer(t *testing.T) {
	tr, calls := trackerWith(t, t.TempDir())

	if got := tr.Usage(""); got.Known {
		t.Error("Usage(\"\") reported data")
	}
	if n := calls(); n != 0 {
		t.Errorf("resolver called %d times for an empty name, want 0", n)
	}
}

// TestMemoryTrackerNil: a manager built without its constructor — how this repo's tests
// avoid the gVisor probe — has no tracker, and cleanup must not panic over it.
func TestMemoryTrackerNil(t *testing.T) {
	var tr *MemoryTracker

	if got := tr.Usage("anything"); got.Known {
		t.Error("nil tracker reported data")
	}
	tr.Forget("anything") // must not panic
}

// TestMemoryTrackerUsage_Unresolvable: a container that is gone for good answers no data
// and caches nothing.
func TestMemoryTrackerUsage_Unresolvable(t *testing.T) {
	calls := 0
	tr := &MemoryTracker{
		resolve: func(string) (string, error) {
			calls++
			return "", os.ErrNotExist
		},
		dirs: make(map[string]string),
		peak: make(map[string]int64),
	}

	if got := tr.Usage("gone"); got.Known {
		t.Error("Usage() reported data for an unresolvable container")
	}
	if len(tr.dirs) != 0 {
		t.Errorf("failed resolve left %d cached dirs, want 0", len(tr.dirs))
	}
	if len(tr.peak) != 0 {
		t.Errorf("failed resolve left %d cached peaks, want 0", len(tr.peak))
	}
}

// writeFile replaces one file of a fixture cgroup directory, standing in for what the
// container did between two samples.
func writeFile(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
}

func TestParseUnifiedCgroupPath(t *testing.T) {
	tests := []struct {
		name     string
		contents string
		want     string
		wantErr  bool
	}{
		{
			name:     "single v2 line",
			contents: "0::/user.slice/user-1000.slice/user@1000.service/user.slice/libpod-conmon-abc.scope\n",
			want:     "/user.slice/user-1000.slice/user@1000.service/user.slice/libpod-conmon-abc.scope",
		},
		{
			name:     "multi-line with v1 controllers",
			contents: "12:memory:/\n11:cpu,cpuacct:/\n0::/system.slice/docker.service\n",
			want:     "/system.slice/docker.service",
		},
		{
			name:     "v2 root",
			contents: "0::\n",
			want:     "/",
		},
		{
			name:     "v1 only",
			contents: "12:memory:/\n11:cpu,cpuacct:/\n",
			wantErr:  true,
		},
		{
			name:     "empty",
			contents: "",
			wantErr:  true,
		},
		{
			name:     "whitespace only",
			contents: " \n\t\n",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseUnifiedCgroupPath(tt.contents)
			if (err != nil) != tt.wantErr {
				t.Fatalf("parseUnifiedCgroupPath(%q) error = %v, wantErr %v", tt.contents, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("parseUnifiedCgroupPath(%q) = %q, want %q", tt.contents, got, tt.want)
			}
		})
	}
}

func TestReadCgroupMemory(t *testing.T) {
	const (
		mb = int64(1024 * 1024)
	)
	tests := []struct {
		name    string
		files   map[string]string
		want    CgroupMemory
		wantErr bool
	}{
		{
			name: "anon, guest RAM, limit and oom kills",
			files: map[string]string{
				"memory.stat":   "anon 104857600\nfile 157286400\nshmem 52428800\nkernel 4194304\n",
				"memory.max":    "536870912\n",
				"memory.events": "high 0\nmax 1\nlow 0\noom 0\noom_kill 3\n",
			},
			// 100 MB of host heaps plus 50 MB of guest RAM, under a 512 MB limit.
			want: CgroupMemory{AnonBytes: 100 * mb, ShmemBytes: 50 * mb, MaxBytes: 512 * mb, OOMKills: 3},
		},
		{
			// cgroup v2 counts shmem as part of file, so the file line says nothing about held memory.
			name: "host page cache does not enter what the sandbox holds",
			files: map[string]string{
				"memory.stat": "anon " + strconv.FormatInt(mb, 10) +
					"\nfile " + strconv.FormatInt(251*mb, 10) +
					"\nshmem " + strconv.FormatInt(200*mb, 10) + "\n",
			},
			want: CgroupMemory{AnonBytes: 1 * mb, ShmemBytes: 200 * mb},
		},
		{
			// "max" (unlimited) behaves like an absent limit: MaxBytes stays 0.
			name: "unlimited memory.max",
			files: map[string]string{
				"memory.stat": "anon 4194304\n", // 4 MB
				"memory.max":  "max\n",
			},
			want: CgroupMemory{AnonBytes: 4 * mb},
		},
		{
			name: "missing memory.max and memory.events are tolerated",
			files: map[string]string{
				"memory.stat": "anon 1048576\n",
			},
			want: CgroupMemory{AnonBytes: 1 * mb},
		},
		{
			name: "events without oom_kill line",
			files: map[string]string{
				"memory.stat":   "anon 1048576\n",
				"memory.events": "high 0\nmax 0\nlow 0\noom 0\n",
			},
			want: CgroupMemory{AnonBytes: 1 * mb},
		},
		{
			// Every caller's number rests on anon, so its absence is no data rather than 0 MB.
			name: "memory.stat without an anon line",
			files: map[string]string{
				"memory.stat": "file 1048576\nslab 4096\n",
			},
			wantErr: true,
		},
		{
			name:    "missing memory.stat",
			files:   map[string]string{"memory.max": "1048576\n"},
			wantErr: true,
		},
		{
			name: "malformed anon",
			files: map[string]string{
				"memory.stat": "anon garbage\n",
			},
			wantErr: true,
		},
		{
			// An oom_kill line that is not a number reads as zero rather than inventing a count.
			name: "malformed oom_kill keeps the counter at zero",
			files: map[string]string{
				"memory.stat":   "anon 1048576\n",
				"memory.events": "oom_kill nope\n",
			},
			want: CgroupMemory{AnonBytes: 1 * mb},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tt.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatalf("write %s: %v", name, err)
				}
			}
			got, err := ReadCgroupMemory(dir)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ReadCgroupMemory() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("ReadCgroupMemory() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestReadCgroupMemory_MissingDir(t *testing.T) {
	if _, err := ReadCgroupMemory(filepath.Join(t.TempDir(), "nonexistent")); err == nil {
		t.Error("expected error for missing cgroup directory")
	}
}

func TestClearCgroupMemoryLimit(t *testing.T) {
	dir := t.TempDir()
	// Simulate a cgroup with a 512 MB limit and no swap.
	if err := os.WriteFile(filepath.Join(dir, "memory.max"), []byte("536870912"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.swap.max"), []byte("0"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A real cgroup has a memory.high file whether or not a limit was set, so the fixture has one.
	if err := os.WriteFile(filepath.Join(dir, "memory.high"), []byte("536870912"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.stat"), []byte("anon 1048576\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := clearCgroupMemoryLimit(dir); err != nil {
		t.Fatalf("clearCgroupMemoryLimit() = %v", err)
	}

	for _, f := range []string{"memory.max", "memory.high", "memory.swap.max"} {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		if string(data) != "max" {
			t.Errorf("%s = %q, want max", f, data)
		}
	}

	// The cleared cgroup reads back as unlimited.
	mem, err := ReadCgroupMemory(dir)
	if err != nil {
		t.Fatalf("ReadCgroupMemory() = %v", err)
	}
	if mem.MaxBytes != 0 {
		t.Errorf("MaxBytes = %d, want 0 (unlimited)", mem.MaxBytes)
	}
}

// The limit and memory.swap.max are what enforce the cap; memory.high is cleared rather than set.
func TestApplyMemoryLimitAt(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"memory.max", "memory.high", "memory.swap.max"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("536870912"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := applyMemoryLimitAt(dir, "kanban-task-x", 512); err != nil {
		t.Fatalf("applyMemoryLimitAt() = %v", err)
	}

	const mb = int64(1) << 20
	read := func(f string) string {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		return string(data)
	}
	if got := read("memory.max"); got != strconv.FormatInt(512*mb, 10) {
		t.Errorf("memory.max = %s, want %d", got, 512*mb)
	}
	if got := read("memory.swap.max"); got != "0" {
		t.Errorf("memory.swap.max = %q, want 0", got)
	}
	if got := read("memory.high"); got != "max" {
		t.Errorf("memory.high = %q, want max — a throttle line stalls an unreclaimable guest", got)
	}

	// A limit of zero is the caller's "no limit" signal, not a write of zero bytes.
	if err := applyMemoryLimitAt(dir, "kanban-task-x", 0); err == nil {
		t.Error("expected an error for a non-positive limit")
	}
}

func TestClearCgroupMemoryLimit_MissingDir(t *testing.T) {
	if err := clearCgroupMemoryLimit(filepath.Join(t.TempDir(), "nonexistent")); err == nil {
		t.Error("expected error for missing cgroup directory")
	}
}
