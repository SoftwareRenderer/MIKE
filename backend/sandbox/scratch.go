package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"mike/backend/fsutil"
	"mike/backend/startup"
	"mike/pkg/logging"
	"mike/pkg/sandboxruntime"
)

// Every build gets one scratch directory, the only host path a build may write, so removing it is one
// RemoveAll. It stays out of the data directory, where the database and TLS key live, because a Dockerfile
// decides how much disk a build needs.

// buildScratchRootName is the directory MIKE makes inside the worktrees root — a tree that is outside
// every checkout and already understood as MIKE-owned scratch.
const buildScratchRootName = "build-scratch"

// buildScratchRoot is injected at startup. Left unset it refuses every build rather than picking a host
// directory of its own; main sets it beside the worktrees root, which is outside every checkout and already
// MIKE-owned.
var buildScratchRoot string

// buildScratchSeq keeps two builds of the same project from naming the same directory.
var buildScratchSeq atomic.Uint64

// SetScratchRoot says where MIKE's per-build scratch directories live. Until it is called the build path
// stays disabled, which is how a test binary that never means to build keeps out of the filesystem.
func SetScratchRoot(root string) { buildScratchRoot = strings.TrimSpace(root) }

// buildScratch is one build's directory.
type buildScratch struct {
	// Dir is the directory itself, named by the build id.
	Dir string
	// ID names the directory and the container, so a leftover says which build left it.
	ID string
	// Output is the subdirectory mounted read-write into the build container.
	Output string

	// peak is the whole scratch directory and outPeak the capped output tree alone, the number the limit is
	// decided on. partial says a sample's walk ran out of its budget, so the figures under it are floors.
	peak    atomic.Int64
	outPeak atomic.Int64
	partial atomic.Bool
	stop    chan struct{}
	done    chan struct{}
}

// newBuildScratch makes the per-build directory. Its name is not a secret: the id exists so that a leftover
// directory or container can be traced back to the build that made it.
func newBuildScratch(projectID, projectName string) (*buildScratch, error) {
	if buildScratchRoot == "" {
		return nil, fmt.Errorf("no scratch root is configured, so an image build has nowhere to write")
	}
	// The id is what ties a leftover to a build in the log; a caller that has no id (a project built from a
	// bare record) still has a name to file it under.
	base := ""
	for _, candidate := range []string{projectID, projectName} {
		if err := sandboxruntime.ValidateProjectName(strings.TrimSpace(candidate)); err == nil {
			base = strings.TrimSpace(candidate)
			break
		}
	}
	if base == "" {
		return nil, fmt.Errorf("the project has no id or name to file its build scratch under")
	}
	id := fmt.Sprintf("%s-%d-%d", base, time.Now().Unix(), buildScratchSeq.Add(1))
	if err := sandboxruntime.ValidateProjectName(id); err != nil {
		return nil, err
	}
	root := filepath.Join(buildScratchRoot, buildScratchRootName)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create the scratch root: %w", err)
	}
	dir := filepath.Join(root, id)
	scratch := &buildScratch{Dir: dir, ID: id, Output: filepath.Join(dir, "out")}
	if err := os.MkdirAll(scratch.ContextDir(), 0o700); err != nil {
		return nil, err
	}
	// One mkdir lands the output tree and the builder's temp directory inside it (scratch.Temp), which the
	// guest is told to expect and never creates for itself.
	if err := os.MkdirAll(scratch.Temp(), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(dir, "base"), 0o755); err != nil {
		return nil, err
	}
	return scratch, nil
}

// BaseArchiveAt is where base image i is written, one per directory: a read-only mount takes a directory,
// and the guest is given the exact name. The 0755 mode suits buildah, which is root in the guest though the
// bind keeps host ownership.
func (s *buildScratch) BaseArchiveAt(i int) string {
	return filepath.Join(s.Dir, "base", fmt.Sprintf("base-%d.tar.gz", i))
}

// FreeBaseArchive removes base archive i, reporting what came back. The guest reads each archive once, at its
// own start, and nothing opens it again afterwards.
func (s *buildScratch) FreeBaseArchive(i int) (int64, bool) {
	archive := s.BaseArchiveAt(i)
	info, err := os.Stat(archive)
	if err != nil {
		return 0, false
	}
	if err := os.Remove(archive); err != nil {
		logging.For(logging.Sandbox).With(logging.BuildID, s.ID).Warnf("base archive %s (%s) could not be freed: %v",
			archive, humanBytes(info.Size()), err)
		return 0, false
	}
	return info.Size(), true
}

// ContextDir is the staged tree, mounted read-only.
func (s *buildScratch) ContextDir() string { return filepath.Join(s.Dir, "context") }

// Temp is the host directory behind the guest's builder temp path. It stays inside the output directory so the
// sampler's disk bound covers what the builder copies there.
func (s *buildScratch) Temp() string { return sandboxruntime.BuildTempHostDir(s.Output) }

// Archive is the one file the build container writes that the host reads: the finished image as a
// docker-archive. One file is what makes its size watchable while the build runs, and the host reads it once,
// when loading the image.
func (s *buildScratch) Archive() string { return filepath.Join(s.Output, "image.tar") }

// Remove deletes the whole directory, reporting rather than failing: a leftover is a Warn naming the path,
// never a build that reports failure after its image loaded.
func (s *buildScratch) Remove() {
	if s == nil {
		return
	}
	s.StopWatch()
	if err := os.RemoveAll(s.Dir); err != nil {
		logging.For(logging.Sandbox).With(logging.BuildID, s.ID).Warnf("build scratch directory left behind at %s: %v", s.Dir, err)
		return
	}
	logging.For(logging.Sandbox).With(logging.BuildID, s.ID).Debugf("removed build scratch %s (peak %s, of which the capped output %s)",
		s.Dir, humanBytes(s.peak.Load()), humanBytes(s.outPeak.Load()))
}

// Peaks returns the whole scratch directory and the capped output tree, each formatted, with a `~` prefixing a
// figure a walk could not finish. The two differ because only the output tree is mounted writable: the staged
// context and the base archives are MIKE's own writes beside it.
func (s *buildScratch) Peaks() (whole, output string) {
	floor := ""
	if s.partial.Load() {
		floor = "~"
	}
	return floor + humanBytes(s.peak.Load()), floor + humanBytes(s.outPeak.Load())
}

// Watch samples the build's bytes. The cap is decided on the output tree, the one tree the container can grow
// without MIKE writing a byte (docs/adr/0002); the whole scratch is sampled only for the figures Peaks reports,
// and the container's own writable layer reaches neither. Past the cap the stop channel closes, and the
// caller's cancelled context kills the container.
func (s *buildScratch) Watch(maxBytes int64, onCancel func()) {
	if s == nil || maxBytes <= 0 {
		return
	}
	s.stop = make(chan struct{})
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		tick := time.NewTicker(buildOutputSampleEvery)
		defer tick.Stop()
		for {
			select {
			case <-s.stop:
				return
			case <-tick.C:
				// Counted from the start every sample rather than kept as a running total: the directory
				// is small next to the walk's cost, and a running total is one more thing to get wrong.
				output, err := fsutil.TreeUsageFor(s.Output, fsutil.WalkBudget{Timeout: buildSampleWalkTimeout})
				if err != nil {
					continue
				}
				if !output.Complete {
					// An incomplete sample never decides the cap; the next tick looks again.
					continue
				}
				if output.Bytes > s.outPeak.Load() {
					s.outPeak.Store(output.Bytes)
				}
				if output.Bytes > maxBytes {
					logging.For(logging.Sandbox).With(logging.BuildID, s.ID).Errorf(
						"build output reached %s, over the %s limit; stopping the build", humanBytes(output.Bytes), humanBytes(maxBytes))
					onCancel()
					return
				}
				whole, err := fsutil.TreeUsageFor(s.Dir, fsutil.WalkBudget{Timeout: buildSampleWalkTimeout})
				if err != nil {
					continue
				}
				if !whole.Complete {
					s.partial.Store(true)
				}
				if whole.Bytes > s.peak.Load() {
					s.peak.Store(whole.Bytes)
				}
			}
		}
	}()
}

// StopWatch ends the sampler. Safe to call twice.
func (s *buildScratch) StopWatch() {
	if s == nil || s.stop == nil {
		return
	}
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	if s.done != nil {
		<-s.done
	}
	s.stop = nil
}

const buildOutputSampleEvery = 2 * time.Second

// buildSampleWalkTimeout bounds one sample's walk: a build's temp tree holds an image's worth of files, and a
// sampler must not outrun the build it watches. An unfinished walk never decides the cap; it marks the figure.
const buildSampleWalkTimeout = time.Second

// buildOutputLimitMB is the resolved startup decision, held as megabytes so the default can stay the
// ladder's own number. It is set once at boot, beside the scratch root.
var buildOutputLimitMB atomic.Int64

// SetBuildOutputLimitMB decides how much disk one build's output directory may hold. A value that
// decides nothing is left to `buildOutputLimitBytes()`, which is the one place the default lives.
func SetBuildOutputLimitMB(mb int64) { buildOutputLimitMB.Store(mb) }

// buildOutputLimitBytes is the cap in force. Nothing injected leaves the default standing: a build with
// no cap is a Dockerfile deciding how much disk this machine has.
func buildOutputLimitBytes() int64 {
	mb := buildOutputLimitMB.Load()
	if mb <= 0 {
		mb = startup.DefaultBuildOutputLimitMB
	}
	return mb << 20
}

// diskUsageFor is a variable so the preflight's refusal is testable: no test can fill a real disk.
var diskUsageFor = fsutil.DiskUsageFor

// requireScratchRoom refuses a build the scratch filesystem cannot hold, before a byte of it is written. The
// message names the need and the free space, since a refusal that says only "no space" cannot be acted on. A
// filesystem that cannot answer has no opinion, and the build proceeds to the cap it can be measured against.
func requireScratchRoom(needed int64, what string) error {
	if needed <= 0 || buildScratchRoot == "" {
		return nil
	}
	usage, err := diskUsageFor(buildScratchRoot)
	if err != nil {
		logging.For(logging.Sandbox).Debugf("the scratch filesystem could not say how much room it holds, so the build is left to the cap: %v", err)
		return nil
	}
	if uint64(needed) > usage.AvailBytes {
		return fmt.Errorf("this build needs %s for %s, and the disk holding %s has %s free: free space there, or narrow what the build has to hold on it",
			humanBytes(needed), what, buildScratchRoot, humanBytes(int64(usage.AvailBytes)))
	}
	return nil
}

// scratchFreeNote is what the scratch filesystem says about itself, for a message about a build that ran out.
// A filesystem that cannot answer adds nothing rather than a guess.
func scratchFreeNote() string {
	if buildScratchRoot == "" {
		return ""
	}
	usage, err := diskUsageFor(buildScratchRoot)
	if err != nil {
		return ""
	}
	return fmt.Sprintf(" The disk holding %s has %s free.", buildScratchRoot, humanBytes(int64(usage.AvailBytes)))
}

// SweepScratch removes every entry left under the scratch root. Nothing is running at boot, so every entry
// was left by a build that was killed, and a leftover build directory is the largest thing MIKE ever writes.
func SweepScratch() {
	if buildScratchRoot == "" {
		return
	}
	root := filepath.Join(buildScratchRoot, buildScratchRootName)
	entries, err := os.ReadDir(root)
	if err != nil {
		if !os.IsNotExist(err) {
			logging.For(logging.Sandbox).Warnf("build scratch sweep could not read %s: %v", root, err)
		}
		return
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	for _, name := range names {
		path := filepath.Join(root, name)
		usage, _ := fsutil.TreeUsageFor(path, fsutil.WalkBudget{})
		if err := os.RemoveAll(path); err != nil {
			logging.For(logging.Sandbox).Warnf("leftover build scratch %s (%s) could not be removed: %v", path, humanBytes(usage.Bytes), err)
			continue
		}
		logging.For(logging.Sandbox).Infof("removed leftover build scratch %s (%s)", path, humanBytes(usage.Bytes))
	}
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
