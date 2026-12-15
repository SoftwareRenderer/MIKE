package sandboxruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateProjectName(t *testing.T) {
	tests := []struct {
		name    string
		project string
		wantErr bool
		errMsg  string
	}{
		{"simple name", "my-project", false, ""},
		{"with spaces", "My Project Name", false, ""},
		{"with underscores", "my_project_v2", false, ""},
		{"with dots", "my.project.name", false, ""},
		{"with slashes", "my/project", false, ""},
		{"mixed valid chars", "My.Project_Name-2.0", false, ""},
		{"single char", "a", false, ""},
		{"numeric", "project123", false, ""},
		{"empty string", "", true, "must not be empty"},
		{"leading dash", "-my-project", true, "must not start with a dash"},
		{"double dash", "--verbose", true, "must not start with a dash"},
		{"dotdot whole name", "..", true, "'..' path segments"},
		{"dotdot escape", "a/../../b", true, "'..' path segments"},
		{"dotdot trailing", "my/..", true, "'..' path segments"},
		{"dotdot leading", "/..", true, "'..' path segments"},
		{"name is a dot", ".", true, "names no directory"},
		{"name is a dot and a slash", "./", true, "names no directory"},
		{"name is a slash", "/", true, "names no directory"},
		{"name is only slashes", "///", true, "names no directory"},
		{"dots inside segment", "my..project", false, ""},
		{"single dot segment", "my/./project", false, ""},
		{"control char newline", "my\nproject", true, "control characters"},
		{"control char tab", "my\tproject", true, "control characters"},
		{"control char null", "my\x00project", true, "control characters"},
		{"control char del", "my\x7fproject", true, "control characters"},
		{"shell injection", "my; rm -rf /", true, "invalid character"},
		{"shell injection pipe", "my | cat", true, "invalid character"},
		{"shell injection backtick", "my`whoami`project", true, "invalid character"},
		{"shell injection dollar", "my$(rm /)project", true, "invalid character"},
		{"parentheses", "my(project)", true, "invalid character"},
		{"angle brackets", "my<project>", true, "invalid character"},
		{"ampersand", "my&project", true, "invalid character"},
		{"exclamation", "my!project", true, "invalid character"},
		{"question mark", "my?project", true, "invalid character"},
		{"asterisk", "my*project", true, "invalid character"},
		{"hash", "my#project", true, "invalid character"},
		{"percent", "my%project", true, "invalid character"},
		{"caret", "my^project", true, "invalid character"},
		{"backslash", "my\\project", true, "invalid character"},
		{"quotes", `my"project"`, true, "invalid character"},
		{"single quote", "my'project", true, "invalid character"},
		{"equals", "my=project", true, "invalid character"},
		{"plus", "my+project", true, "invalid character"},
		{"comma", "my,project", true, "invalid character"},
		{"colon", "my:project", true, "invalid character"},
		{"semicolon", "my;project", true, "invalid character"},
		{"at sign", "my@project", true, "invalid character"},
		{"very long name", "a" + strings.Repeat("b", 256), true, "exceed 256"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateProjectName(tt.project)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateProjectName(%q) error = %v, wantErr %v", tt.project, err, tt.wantErr)
			}
			if tt.errMsg != "" && err != nil && !strings.Contains(err.Error(), tt.errMsg) {
				t.Errorf("ValidateProjectName(%q) error = %q, want error containing %q", tt.project, err.Error(), tt.errMsg)
			}
		})
	}
}

// TestCleanupStaleContainers_UnreachablePodmanIsBestEffort: a podman that cannot answer ends the startup
// sweep with nothing removed and no panic, rather than blocking or crashing server startup.
func TestCleanupStaleContainers_UnreachablePodmanIsBestEffort(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no podman on PATH

	rt := NewRuntimeWithBoot(Boot{})
	if got := rt.CleanupStaleContainers("test", "kanban-sandbox-"); got != nil {
		t.Errorf("CleanupStaleContainers = %v with no podman, want nil", got)
	}
}

// TestStaleContainerNamesLeavesRunningContainersAlone: the startup sweep matches a whole name
// family by prefix, so a running container it removes belongs to somebody else who is still using
// it — a second server on the host, or a unit test that builds a sandbox manager while a real
// server is serving language sessions. The name the sweep wants back is only ever held by a
// leftover, and Create removes a same-named leftover itself.
func TestStaleContainerNamesLeavesRunningContainersAlone(t *testing.T) {
	running := map[string]bool{
		"kanban-ext-gopls-live":     true,
		"kanban-sandbox-task-live":  true,
		"kanban-ext-gopls-leftover": false,
	}
	isRunning := func(name string) (bool, error) {
		if name == "kanban-ext-uninspectable" {
			return false, os.ErrPermission
		}
		return running[name], nil
	}

	got := staleContainerNames([]string{
		"kanban-ext-gopls-live",
		"kanban-sandbox-task-live",
		"kanban-ext-gopls-leftover",
		"kanban-ext-uninspectable",
	}, isRunning)

	want := map[string]bool{"kanban-ext-gopls-leftover": true, "kanban-ext-uninspectable": true}
	if len(got) != len(want) {
		t.Fatalf("sweep list = %v, want exactly %v", got, want)
	}
	for _, name := range got {
		if !want[name] {
			t.Errorf("sweep list contains %q (running containers must never be swept)", name)
		}
	}
}

// TestStaleContainerNamesKeepsEverythingWhenStateIsUnreadable: a podman that cannot answer the
// state query is exactly the half-dead state a leftover is in, so the sweep must not lose its one
// chance to clear the name.
func TestStaleContainerNamesKeepsEverythingWhenStateIsUnreadable(t *testing.T) {
	isRunning := func(string) (bool, error) { return false, os.ErrClosed }
	got := staleContainerNames([]string{"kanban-sandbox-a", "kanban-sandbox-b"}, isRunning)
	if len(got) != 2 {
		t.Errorf("sweep list = %v, want both containers", got)
	}
}

// TestBootDeclinesTheHostSweepByDefault pins the shape of the claim: the boot sweep deletes every
// stale kanban-* container family, which is a host-wide delete, so a Runtime built without a Boot
// declines it. That is what keeps a test binary from wiping a live server's sandboxes by forgetting to
// set a variable, and both sandbox managers are handed the same value from startup.Config, so the task
// family and the extension family stay under one decision.
func TestBootDeclinesTheHostSweepByDefault(t *testing.T) {
	if NewRuntimeWithBoot(Boot{}).Boot().SweepStaleContainersAtBoot {
		t.Error("the zero Boot claims the host's container namespace")
	}
	if NewRuntimeWithBoot(Boot{}).Boot().AgentPath != "" {
		t.Error("the zero Boot overrides where the bridge binary is found")
	}

	claim := Boot{SweepStaleContainersAtBoot: true, AgentPath: "/opt/bridge/sandbox-bridge"}
	rt := NewRuntimeWithBoot(claim)
	if !rt.Boot().SweepStaleContainersAtBoot {
		t.Error("NewRuntimeWithBoot lost the claim it was built with")
	}
	if rt.Boot().AgentPath != claim.AgentPath {
		t.Errorf("Boot().AgentPath = %q, want %q", rt.Boot().AgentPath, claim.AgentPath)
	}
}

// TestGetAgentBinaryPathPrefersTheWiredPath: the override is used when the file is there and ignored
// when it is not, so a stale MIKE_AGENT_PATH-style override cannot point a task at the wrong binary.
func TestGetAgentBinaryPathPrefersTheWiredPath(t *testing.T) {
	bridge := filepath.Join(t.TempDir(), "sandbox-bridge")
	if err := os.WriteFile(bridge, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := NewRuntimeWithBoot(Boot{AgentPath: bridge}).GetAgentBinaryPath()
	if err != nil {
		t.Fatalf("GetAgentBinaryPath with the wired path: %v", err)
	}
	if got != bridge {
		t.Errorf("GetAgentBinaryPath = %q, want the wired path %q", got, bridge)
	}

	missing := filepath.Join(t.TempDir(), "not-here")
	if got, err := NewRuntimeWithBoot(Boot{AgentPath: missing}).GetAgentBinaryPath(); err == nil && got == missing {
		t.Error("a wired path that does not exist was used instead of the search fallback")
	}
}
