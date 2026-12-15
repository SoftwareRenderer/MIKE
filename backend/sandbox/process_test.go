package sandbox

// A process inside a container: the one-shot command, the long-lived agent process, and the
// configuration each entry point must carry with it.

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"mike/backend/testutil/sandboxcheck"
	"mike/backend/types"
)

func TestExec(t *testing.T) {
	sm := NewSandboxManager(bootWithBridge(t))
	sandboxcheck.Require(t, BaseImage)

	dir := taskWorktreeDir(t)
	taskID := "test-exec-task"

	_, err := sm.Create(taskID, dir, &types.Project{Name: "test-proj"}, SandboxOpts{})
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	t.Cleanup(func() {
		_ = sm.Stop(taskID)
	})

	testFile := filepath.Join(dir, "hello.txt")
	if err := os.WriteFile(testFile, []byte("hello from sandbox"), 0644); err != nil {
		t.Fatalf("write test file: %v", err)
	}

	output, err := sm.Exec(taskID, "cat hello.txt")
	if err != nil {
		t.Fatalf("exec: %v", err)
	}
	// The guest's cat may leave the trailing newline or drop it.
	if output != "hello from sandbox" && output != "hello from sandbox\n" {
		t.Fatalf("unexpected output: %q", output)
	}

	_, err = sm.Exec(taskID, "echo 'modified' > hello.txt")
	if err != nil {
		t.Fatalf("exec write: %v", err)
	}

	data, err := os.ReadFile(testFile)
	if err != nil {
		t.Fatalf("read modified file: %v", err)
	}
	if string(data) != "modified\n" {
		t.Fatalf("unexpected file content: %q", string(data))
	}
}

func TestExecWithInput(t *testing.T) {
	sm := NewSandboxManager(bootWithBridge(t))
	sandboxcheck.Require(t, BaseImage)

	dir := taskWorktreeDir(t)
	taskID := "test-exec-input-task"

	_, err := sm.Create(taskID, dir, &types.Project{Name: "test-proj"}, SandboxOpts{})
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	t.Cleanup(func() {
		// The files are owned by root inside the container, so the guest removes them.
		_, _ = sm.Exec(taskID, "rm -rf test_input.txt sub")
		_ = sm.Stop(taskID)
	})

	content := []byte("line1\nline2\nline3")
	output, err := sm.ExecWithInput(taskID, "cat > test_input.txt", content)
	if err != nil {
		t.Fatalf("exec with input: %v (output: %s)", err, output)
	}

	data, err := os.ReadFile(filepath.Join(dir, "test_input.txt"))
	if err != nil {
		t.Fatalf("read file: %v", err)
	}
	if string(data) != string(content) {
		t.Fatalf("unexpected content: %q (expected %q)", string(data), string(content))
	}

	specialContent := []byte("hello 'world' && echo $PATH > /dev/null")
	_, err = sm.ExecWithInput(taskID, "mkdir -p sub && cat > sub/special.txt", specialContent)
	if err != nil {
		t.Fatalf("exec with special chars: %v", err)
	}
	data, err = os.ReadFile(filepath.Join(dir, "sub", "special.txt"))
	if err != nil {
		t.Fatalf("read special file: %v", err)
	}
	if string(data) != string(specialContent) {
		t.Fatalf("unexpected special content: %q (expected %q)", string(data), string(specialContent))
	}
}

func TestBinaryAvailable(t *testing.T) {
	sm := NewSandboxManager(bootWithBridge(t))
	sandboxcheck.Require(t, BaseImage)

	dir := taskWorktreeDir(t)
	taskID := "test-binary-available-task"

	_, err := sm.Create(taskID, dir, &types.Project{Name: "test-proj"}, SandboxOpts{})
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	t.Cleanup(func() {
		_ = sm.Stop(taskID)
	})

	available := sm.BinaryAvailable(taskID, "pi")
	t.Logf("pi available in container: %v", available)

	if sm.BinaryAvailable("nonexistent-task", "pi") {
		t.Error("expected BinaryAvailable to return false for non-existent task")
	}

	if sm.BinaryAvailable(taskID, "") {
		t.Error("expected BinaryAvailable to return false for empty binary name")
	}
}

func TestStartProcess(t *testing.T) {
	sm := NewSandboxManager(bootWithBridge(t))
	sandboxcheck.Require(t, BaseImage)

	dir := taskWorktreeDir(t)
	taskID := "test-startprocess-task"

	_, err := sm.Create(taskID, dir, &types.Project{Name: "test-proj"}, SandboxOpts{})
	if err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	t.Cleanup(func() {
		_ = sm.Stop(taskID)
	})

	ph, err := sm.StartProcess(taskID, "cat", nil)
	if err != nil {
		t.Fatalf("start process: %v", err)
	}
	testInput := []byte("hello from process")
	n, err := ph.Stdin.Write(testInput)
	if err != nil {
		t.Fatalf("write to stdin: %v", err)
	}
	if n != len(testInput) {
		t.Fatalf("short write: wrote %d, expected %d", n, len(testInput))
	}

	// Closing stdin is what ends the guest's `cat`.
	ph.Stdin.Close()

	output, err := io.ReadAll(ph.Stdout)
	if err != nil {
		t.Fatalf("read from stdout: %v", err)
	}
	if string(output) != string(testInput) {
		t.Fatalf("unexpected output: %q (expected %q)", string(output), string(testInput))
	}

	ph.Stdout.Close()

	// The Wait is what releases the pipes the caller owns.
	_ = ph.Cmd.Wait()
}

// TestStartProcess_NonexistentTask: a key with no container behind it is refused by name, before
// anything is asked of podman — so this test needs no container and is not gated on one.
func TestStartProcess_NonexistentTask(t *testing.T) {
	sm := NewSandboxManager(bootWithBridge(t))

	_, err := sm.StartProcess("nonexistent-task", "echo", []string{"hello"})
	if err == nil {
		t.Fatal("expected error for non-existent task")
	}
}

// TestExecEntryPointsCarryTheWholeSandboxConfig: each exec entry point creates the container itself
// when none is running, so each one has to hand `Create` the whole Sandbox Configuration — the memory
// limit, the declared mounts and the environment. An entry point that dropped a field would run its
// commands in a container missing configuration nobody told it about.
func TestExecEntryPointsCarryTheWholeSandboxConfig(t *testing.T) {
	sandboxcheck.Require(t, BaseImage)

	for _, tc := range []struct {
		name string
		// run creates the container through one entry point and answers with the guest's output and
		// the key its container is tracked under, so the subtest can stop it.
		run  func(t *testing.T, sm *SandboxManager) (out, key string, err error)
		want []string
	}{
		{
			name: "ExecProject carries the mounts and the envs",
			run: func(t *testing.T, sm *SandboxManager) (string, string, error) {
				dir := t.TempDir()
				project := &types.Project{ID: "test-execproj-fullcfg", Name: "test-execproj", Path: dir}
				mountDir := filepath.Join(dir, "custom-mount")
				if err := os.MkdirAll(mountDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(mountDir, "marker"), []byte("on-the-mount\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				opts := SandboxOpts{
					MemoryLimit:   512,
					SandboxMounts: []types.SandboxMount{{HostPath: mountDir, ContainerPath: "/mnt/custom", Mode: "rw"}},
					SandboxEnvs:   []types.SandboxEnv{{Key: "TEST_SANDBOX_VAR", Value: "hello"}},
				}
				out, err := sm.ExecProject(project, "echo $TEST_SANDBOX_VAR && cat /mnt/custom/marker", opts)
				return out, "proj:" + project.ID, err
			},
			want: []string{"hello", "on-the-mount"},
		},
		{
			name: "ExecProjectWithInput carries the envs alongside the bytes it pipes in",
			run: func(t *testing.T, sm *SandboxManager) (string, string, error) {
				project := &types.Project{ID: "test-execproj-input-fullcfg", Name: "test-execproj-input", Path: t.TempDir()}
				opts := SandboxOpts{
					MemoryLimit: 256,
					SandboxEnvs: []types.SandboxEnv{{Key: "INPUT_TEST_VAR", Value: "works"}},
				}
				out, err := sm.ExecProjectWithInput(project, "cat && echo $INPUT_TEST_VAR", []byte("stdin-data\n"), opts)
				return out, "proj:" + project.ID, err
			},
			want: []string{"stdin-data", "works"},
		},
		{
			name: "a task container carries the envs its Create was given",
			run: func(t *testing.T, sm *SandboxManager) (string, string, error) {
				const taskID = "test-exectask-fullcfg"
				opts := SandboxOpts{
					MemoryLimit: 128,
					SandboxEnvs: []types.SandboxEnv{{Key: "TASK_TEST_VAR", Value: "task-value"}},
				}
				if _, err := sm.Create(taskID, taskWorktreeDir(t), &types.Project{Name: "test-exectask"}, opts); err != nil {
					return "", taskID, err
				}
				out, err := sm.Exec(taskID, "echo $TASK_TEST_VAR")
				return out, taskID, err
			},
			want: []string{"task-value"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sm := NewSandboxManager(bootWithBridge(t))
			out, key, err := tc.run(t, sm)
			t.Cleanup(func() { _ = sm.Stop(key) })
			if err != nil {
				t.Fatalf("%v (output: %s)", err, out)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Errorf("the guest answered %q, which is missing %q — the configuration never reached the container",
						out, want)
				}
			}
		})
	}
}

// TestEnsureProjectContainerRecreatesAContainerThatNoLongerMatches: the running project container
// holds the configuration of its row as it was at creation, so a container that does not match the
// row is recreated rather than reused — whether the container stopped between calls or the project
// moved to a new path.
func TestEnsureProjectContainerRecreatesAContainerThatNoLongerMatches(t *testing.T) {
	sandboxcheck.Require(t, BaseImage)

	t.Run("a stopped container comes back with the new config", func(t *testing.T) {
		sm := NewSandboxManager(bootWithBridge(t))
		project := &types.Project{ID: "test-recreate-proj", Name: "test-recreate", Path: t.TempDir()}

		if _, err := sm.ExecProject(project, "echo ok", SandboxOpts{SandboxEnvs: []types.SandboxEnv{{Key: "RECREATE_VAR", Value: "v1"}}}); err != nil {
			t.Fatalf("first ExecProject: %v", err)
		}
		_ = sm.Stop("proj:" + project.ID)

		output, err := sm.ExecProject(project, "echo $RECREATE_VAR",
			SandboxOpts{SandboxEnvs: []types.SandboxEnv{{Key: "RECREATE_VAR", Value: "v2"}}})
		t.Cleanup(func() { _ = sm.Stop("proj:" + project.ID) })
		if err != nil {
			t.Fatalf("second ExecProject (recreate): %v", err)
		}
		if !strings.Contains(output, "v2") {
			t.Fatalf("expected recreated container to have new env var v2, got: %q", output)
		}
	})

	t.Run("a moved checkout is remounted", func(t *testing.T) {
		sm := NewSandboxManager(bootWithBridge(t))
		projectID := "test-stale-mount-proj"
		project := &types.Project{ID: projectID, Name: "test-stale-mount"}
		taskID := "proj:" + projectID
		t.Cleanup(func() { _ = sm.Stop(taskID) })

		// Create the project container at dir1, then "move" the project to dir2.
		dir1, dir2 := t.TempDir(), t.TempDir()
		project.Path = dir1

		if err := sm.ensureProjectContainer(taskID, project, SandboxOpts{}); err != nil {
			t.Fatalf("initial ensureProjectContainer: %v", err)
		}

		mountPath := "/home/sandbox/" + project.Name
		source := func() string {
			sm.mu.Lock()
			containerName := sm.active[taskID]
			sm.mu.Unlock()
			got, err := sm.rt.GetContainerMountSource(containerName, mountPath)
			if err != nil {
				t.Fatalf("GetContainerMountSource: %v", err)
			}
			return got
		}

		if got := source(); filepath.Clean(got) != filepath.Clean(dir1) {
			t.Fatalf("expected mount source %q, got %q", dir1, got)
		}

		// ensureProjectContainer with the new path must recreate the container
		// (the old one is still running) so its mount points at dir2.
		project.Path = dir2
		if err := sm.ensureProjectContainer(taskID, project, SandboxOpts{}); err != nil {
			t.Fatalf("ensureProjectContainer after move: %v", err)
		}
		if got := source(); filepath.Clean(got) != filepath.Clean(dir2) {
			t.Fatalf("expected recreated mount source %q, got %q", dir2, got)
		}
	})
}
