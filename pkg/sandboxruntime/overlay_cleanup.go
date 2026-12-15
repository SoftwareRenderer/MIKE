package sandboxruntime

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"mike/pkg/logging"
)

// RemoveContainer force-removes a container, clearing the stale overlay files that can block `rm -f`.
func (r *Runtime) RemoveContainer(name string) error {
	_, err := r.PodmanExec("rm", "-f", name)
	if err == nil {
		return nil
	}
	r.cleanOverlayMergedDir(name)
	_, err = r.PodmanExec("rm", "-f", name)
	if err == nil {
		return nil
	}
	return fmt.Errorf("podman rm -f %s: %w", name, err)
}

// containerMergedDir returns the merged directory podman reports for one container. The caller
// deletes what it returns, so an answer that is not one is an error.
func (r *Runtime) containerMergedDir(name string) (string, error) {
	if running, err := r.IsRunning(name); err == nil && running {
		return "", fmt.Errorf("container %s is running", name)
	}
	out, err := r.PodmanExec("inspect", "-f", "{{.GraphDriver.Data.MergedDir}}", name)
	if err != nil {
		return "", fmt.Errorf("inspect %s: %w", name, err)
	}
	return mergedDirFromInspect(name, string(out))
}

// mergedDirFromInspect judges the inspect answer before anything is deleted from it. A field podman
// does not have prints "<no value>" rather than failing, so the shape is what does the checking.
func mergedDirFromInspect(name, inspectOut string) (string, error) {
	merged := strings.TrimSpace(inspectOut)
	if !filepath.IsAbs(merged) || merged != filepath.Clean(merged) || filepath.Base(merged) != "merged" {
		return "", fmt.Errorf("container %s has no overlay merged directory (inspect said %q)", name, merged)
	}
	return merged, nil
}

// cleanOverlayMergedDir empties the one merged directory that can keep `rm -f` from finishing. It
// comes from inspect, never from a walk of the storage root: the other merged directories there belong
// to containers this server does not own, and are live mounts.
func (r *Runtime) cleanOverlayMergedDir(name string) {
	merged, err := r.containerMergedDir(name)
	if err != nil {
		logging.For(logging.Runtime).Infof("overlay cleanup skipped for %s: %v", name, err)
		return
	}
	files, err := os.ReadDir(merged)
	if err != nil {
		logging.For(logging.Runtime).Infof("overlay cleanup skipped for %s: cannot read %s: %v", name, merged, err)
		return
	}
	var leftovers []string
	for _, f := range files {
		if err := os.RemoveAll(filepath.Join(merged, f.Name())); err != nil {
			leftovers = append(leftovers, f.Name())
		}
	}
	if len(leftovers) > 0 {
		// Reported, not fatal: the caller is removing a container, and a leftover in a merged directory
		// the server does not own is the operator's to see rather than a reason to stop the removal.
		logging.For(logging.Runtime).Warnf("overlay cleanup left entries in %s: %s", merged, strings.Join(leftovers, ", "))
	}
}
