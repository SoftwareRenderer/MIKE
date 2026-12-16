package sandbox

// Who is given the grant that keeps a container's git from refusing the repository it mounts: every task
// container, no project container, and never at the cost of the git configuration the project set.

import (
	"reflect"
	"strings"
	"testing"

	"mike/backend/types"
)

func trustEnvArgs(args []string) []string {
	var out []string
	for i := 0; i+1 < len(args); i += 2 {
		if args[i] == "-e" && strings.HasPrefix(args[i+1], "GIT_CONFIG_") {
			out = append(out, args[i+1])
		}
	}
	return out
}

func TestGitTrustArgsGrantsTaskContainerItsWorktree(t *testing.T) {
	got, err := gitTrustArgs("t1", SandboxOpts{}, "/home/sandbox/proj")
	if err != nil {
		t.Fatalf("gitTrustArgs: %v", err)
	}
	want := []string{
		"GIT_CONFIG_KEY_0=safe.directory",
		"GIT_CONFIG_VALUE_0=/home/sandbox/proj",
		"GIT_CONFIG_COUNT=1",
	}
	if got := trustEnvArgs(got); !reflect.DeepEqual(got, want) {
		t.Errorf("task container's git grant = %v, want %v", got, want)
	}
}

// TestGitTrustArgsLeavesAProjectContainerAlone: a project's container is the person's own shell around
// their own checkout, where a git that refuses the repository is news they want rather than something
// MIKE overrules.
func TestGitTrustArgsLeavesAProjectContainerAlone(t *testing.T) {
	got, err := gitTrustArgs(ProjectKey("p1"), SandboxOpts{}, "/srv/project")
	if err != nil || got != nil {
		t.Errorf("project container got a git grant: %v (err %v)", got, err)
	}
}

// TestGitTrustArgsKeepsTheProjectsOwnGitConfig: the numbering continues what both configured environment
// sources carry, so the project's own git entries stay in the container.
func TestGitTrustArgsKeepsTheProjectsOwnGitConfig(t *testing.T) {
	opts := SandboxOpts{
		SandboxEnvs: []types.SandboxEnv{{Key: "GIT_CONFIG_KEY_0", Value: "credential.helper"}, {Key: "GIT_CONFIG_VALUE_0", Value: "store"}},
		AgentSandbox: &types.AgentSandbox{
			Envs: []types.SandboxEnv{{Key: "GIT_CONFIG_KEY_1", Value: "color.ui"}},
		},
	}
	got, err := gitTrustArgs("t1", opts, "/home/sandbox/proj")
	if err != nil {
		t.Fatalf("gitTrustArgs: %v", err)
	}
	want := []string{
		"GIT_CONFIG_KEY_2=safe.directory",
		"GIT_CONFIG_VALUE_2=/home/sandbox/proj",
		"GIT_CONFIG_COUNT=3",
	}
	if got := trustEnvArgs(got); !reflect.DeepEqual(got, want) {
		t.Errorf("task container's git grant = %v, want %v", got, want)
	}
}

// TestGitTrustArgsRefusesAnUnreadableNumbering: a configured name that cannot be numbered is refused here
// too, rather than guessed at.
func TestGitTrustArgsRefusesAnUnreadableNumbering(t *testing.T) {
	opts := SandboxOpts{SandboxEnvs: []types.SandboxEnv{{Key: "GIT_CONFIG_KEY_alpha", Value: "x"}}}
	if _, err := gitTrustArgs("t1", opts, "/home/sandbox/proj"); err == nil {
		t.Fatal("a numbering that cannot be read was accepted; the container must be refused")
	}
}
