package sandboxruntime

// What git must be told to trust inside a task container, and how that grant fits beside the git
// configuration a project or an agent extension already set.

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The numbered configuration git reads from the environment. git reads exactly GIT_CONFIG_COUNT numbered
// entries and ignores the rest without saying so, so a grant continues the numbering a container already
// carries rather than opening a second count of its own.
const (
	gitConfigCountName   = "GIT_CONFIG_COUNT"
	gitConfigKeyPrefix   = "GIT_CONFIG_KEY_"
	gitConfigValuePrefix = "GIT_CONFIG_VALUE_"
)

// GitTrustArgs returns the `-e` arguments that tell a container's git the directory it was handed is its
// own to work in. A task's worktree reaches the guest as a bind mount, so its owner is whoever created it on
// the host, and a git running as another uid inside the guest refuses every command with "detected dubious
// ownership". The server's own git is granted in /etc/gitconfig by the deployment image (docs/docker.md);
// that file is not in the sandbox image, so a task container answers for its git here. The grant names one
// path rather than `*`: what a task's git may be pointed at is what this function was handed, and nothing a
// repository chose.
//
// configuredNames is the environment names this container already carries, so the numbered entries appended
// here continue them. A name git cannot number is returned as an error and the caller refuses the container:
// guessing where the numbering resumes would silently drop either the operator's keys or this grant.
func GitTrustArgs(configuredNames []string, path string) ([]string, error) {
	if path == "" {
		return nil, errors.New("git cannot be granted an empty directory")
	}
	start := 0
	for _, name := range configuredNames {
		if name == gitConfigCountName || !strings.HasPrefix(name, gitConfigKeyPrefix) {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(name, gitConfigKeyPrefix))
		if err != nil || n < 0 {
			return nil, fmt.Errorf("sandbox environment %s is not a numbered git configuration", name)
		}
		if n+1 > start {
			start = n + 1
		}
	}

	return []string{
		"-e", fmt.Sprintf("%s%d=safe.directory", gitConfigKeyPrefix, start),
		"-e", fmt.Sprintf("%s%d=%s", gitConfigValuePrefix, start, path),
		"-e", fmt.Sprintf("%s=%d", gitConfigCountName, start+1),
	}, nil
}
