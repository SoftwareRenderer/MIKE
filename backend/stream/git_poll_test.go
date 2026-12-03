package stream

// What the branch watcher tells the board when it watches a project's .git directory over the
// real fsnotify loop: a branch switch arrives, a detached HEAD arrives as its short SHA, the same
// value twice arrives once, a directory that is not a checkout says nothing, and a project that
// was never watched has nothing to unwatch. Which project an event belongs to, given two watched
// directories, is pinned deterministically in branch_watcher_watch_test.go.

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"mike/backend/testutil/testgit"
)

// TestBranchWatcherLifecycle covers a branch switch over the real fsnotify loop reaching the board, and
// Unwatch leaving the project behind.
func TestBranchWatcherLifecycle(t *testing.T) {
	projID := "test-project"
	f := newWatcherFixture(t, projID, "test")
	repoDir := f.RepoDir

	var mu sync.Mutex
	var branches []string
	bw, err := NewBranchWatcher(func(projectID, branch string) {
		mu.Lock()
		branches = append(branches, branch)
		mu.Unlock()
	})
	if err != nil {
		t.Skipf("skip branch watcher test (inotify limit): %v", err)
	}
	go bw.StartEventLoop()
	defer bw.Close()

	err = bw.Watch(projID, repoDir)
	if err != nil {
		t.Skipf("skip branch watcher test (inotify limit): %v", err)
	}

	// The loop needs one settle window before it reports an event.
	time.Sleep(100 * time.Millisecond)

	// Writing .git/HEAD is how a branch switch arrives.
	headPath := filepath.Join(repoDir, ".git", "HEAD")
	err = os.WriteFile(headPath, []byte("ref: refs/heads/feature-test\n"), 0o644)
	if err != nil {
		t.Fatalf("write HEAD: %v", err)
	}

	timeout := time.After(2 * time.Second)
	detected := false
	for !detected {
		mu.Lock()
		for _, b := range branches {
			if b == "feature-test" {
				detected = true
				break
			}
		}
		mu.Unlock()
		if detected {
			break
		}
		select {
		case <-timeout:
			t.Fatalf("timed out waiting for branch change detection; got branches: %v", branches)
		case <-time.After(50 * time.Millisecond):
		}
	}

	bw.Unwatch(projID)

	bw.mu.Lock()
	_, exists := bw.projects[projID]
	bw.mu.Unlock()
	if exists {
		t.Fatal("expected branch watcher to be cleaned up after Unwatch")
	}
}

// TestBranchWatcherHandlesNonGitDir covers a directory that is not a checkout: it broadcasts nothing, and
// Unwatch after a failed Watch is harmless.
func TestBranchWatcherHandlesNonGitDir(t *testing.T) {
	tmpDir := t.TempDir()
	nonGitDir := filepath.Join(tmpDir, "not-a-repo")
	os.MkdirAll(nonGitDir, 0o755)

	var mu sync.Mutex
	var broadcastCount int
	bw, err := NewBranchWatcher(func(projectID, branch string) {
		mu.Lock()
		broadcastCount++
		mu.Unlock()
	})
	if err != nil {
		t.Skipf("skip non-git dir test (inotify limit): %v", err)
	}
	go bw.StartEventLoop()
	defer bw.Close()

	err = bw.Watch("non-git-project", nonGitDir)
	if err != nil {
		// A missing .git directory may fail the watch. Neither answer is a failure here.
		t.Logf("watch non-git dir (expected error): %v", err)
	}

	// The loop needs one settle window before it reports an event.
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	count := broadcastCount
	mu.Unlock()
	if count > 0 {
		t.Fatalf("expected no broadcasts for non-git dir, got %d", count)
	}

	bw.Unwatch("non-git-project")
}

// TestBranchWatcherDetectsDetachedHEAD covers a detached HEAD, which arrives as its short SHA.
func TestBranchWatcherDetectsDetachedHEAD(t *testing.T) {
	repoDir := t.TempDir()
	testgit.RepoAtMessage(t, repoDir, "Initial")

	out, err := exec.Command("git", "-C", repoDir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	fullSHA := string(out[:40])
	shortSHA := fullSHA[:7]

	var mu sync.Mutex
	var branches []string
	bw, err := NewBranchWatcher(func(projectID, branch string) {
		mu.Lock()
		branches = append(branches, branch)
		mu.Unlock()
	})
	if err != nil {
		t.Skipf("skip detached HEAD test (inotify limit): %v", err)
	}
	go bw.StartEventLoop()
	defer bw.Close()

	err = bw.Watch("test-project", repoDir)
	if err != nil {
		t.Skipf("skip detached HEAD test (inotify limit): %v", err)
	}

	// The loop needs one settle window before it reports an event.
	time.Sleep(100 * time.Millisecond)

	// A raw SHA in .git/HEAD is a detached HEAD.
	headPath := filepath.Join(repoDir, ".git", "HEAD")
	err = os.WriteFile(headPath, []byte(fullSHA+"\n"), 0o644)
	if err != nil {
		t.Fatalf("write detached HEAD: %v", err)
	}

	timeout := time.After(2 * time.Second)
	detected := false
	for !detected {
		mu.Lock()
		for _, b := range branches {
			if b == shortSHA {
				detected = true
				break
			}
		}
		mu.Unlock()
		if detected {
			break
		}
		select {
		case <-timeout:
			t.Fatalf("timed out waiting for detached HEAD detection; got branches: %v, expected short SHA: %s", branches, shortSHA)
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// TestBranchWatcherDuplicateEvents covers the same branch written twice, which produces one broadcast.
func TestBranchWatcherDuplicateEvents(t *testing.T) {
	repoDir := t.TempDir()
	testgit.RepoAtMessage(t, repoDir, "Initial")

	var mu sync.Mutex
	var broadcastCount int
	bw, err := NewBranchWatcher(func(projectID, branch string) {
		mu.Lock()
		broadcastCount++
		mu.Unlock()
	})
	if err != nil {
		t.Skipf("skip duplicate events test (inotify limit): %v", err)
	}
	go bw.StartEventLoop()
	defer bw.Close()

	err = bw.Watch("test-project", repoDir)
	if err != nil {
		t.Skipf("skip duplicate events test (inotify limit): %v", err)
	}

	// The loop needs one settle window before it reports an event.
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	broadcastCount = 0
	mu.Unlock()

	headPath := filepath.Join(repoDir, ".git", "HEAD")
	for i := 0; i < 3; i++ {
		err = os.WriteFile(headPath, []byte("ref: refs/heads/same-branch\n"), 0o644)
		if err != nil {
			t.Fatalf("write HEAD: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	time.Sleep(200 * time.Millisecond)

	mu.Lock()
	count := broadcastCount
	mu.Unlock()

	// The first write moves the branch; the writes after it repeat it.
	if count != 1 {
		t.Fatalf("expected 1 broadcast for branch change, got %d", count)
	}
}
