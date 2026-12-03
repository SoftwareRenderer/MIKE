package stream

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/fsnotify/fsnotify"

	"mike/pkg/logging"
)

// runWatcherEventLoop dispatches fsnotify events to handleEvent until the watcher is closed. prefix names
// the watcher in log messages.
func runWatcherEventLoop(w *fsnotify.Watcher, prefix string, handleEvent func(fsnotify.Event)) {
	logging.For(logging.Stream).Infof("event loop started (%s)", prefix)
	for {
		select {
		case event, ok := <-w.Events:
			if !ok {
				return
			}
			handleEvent(event)
		case err, ok := <-w.Errors:
			if !ok {
				return
			}
			logging.For(logging.Stream).Warnf("event loop error (%s): %v", prefix, err)
		}
	}
}

// addRecursiveWatcher adds dir and every subdirectory to the watcher and records each path in pathCache.
// A directory skipDir names is skipped together with its subtree.
func addRecursiveWatcher(w *fsnotify.Watcher, pathCache map[string]string, dir, value string, skipDir func(name string) bool) error {
	if err := w.Add(dir); err != nil {
		return err
	}
	pathCache[dir] = value
	pathCache[dir+string(filepath.Separator)] = value
	return filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && path != dir {
			if skipDir(d.Name()) {
				return filepath.SkipDir
			}
			_ = w.Add(path)
			pathCache[path] = value
			pathCache[path+string(filepath.Separator)] = value
		}
		return nil
	})
}

// dropWatchedTree removes dir and every key recorded below it, undoing addRecursiveWatcher. Callers hold
// the lock guarding pathCache.
func dropWatchedTree(pathCache map[string]string, dir string) {
	prefix := dir + string(filepath.Separator)
	for p := range pathCache {
		if p == dir || strings.HasPrefix(p, prefix) {
			delete(pathCache, p)
		}
	}
}

// lookupWatchedOwner returns the owner addRecursiveWatcher recorded for path or for one of its ancestors,
// or "" for none. It reads both the bare and the separator-terminated form of each directory. Callers hold
// the lock guarding pathCache.
func lookupWatchedOwner(pathCache map[string]string, path string) string {
	dir := path
	for {
		if value, ok := pathCache[dir]; ok {
			return value
		}
		if value, ok := pathCache[dir+string(filepath.Separator)]; ok {
			return value
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
