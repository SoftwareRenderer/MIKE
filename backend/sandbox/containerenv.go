package sandbox

import (
	"fmt"

	"mike/backend/types"
	"mike/pkg/logging"
)

// containerEnvArgs returns the -e flags for a sandbox container: the variables configured for it and
// nothing else, lowest priority first (podman takes the last -e). Nothing is invented here: -e overrides
// the image's ENV, so a hardcoded PATH or TERM would silently replace what the image sets.
//
// It returns an error and Create refuses to start the container on one, because emitting what parsed and
// dropping the rest produces a container with an environment nobody configured. types.SandboxEnvArgs
// assembles the list and cannot produce a bare `-e NAME`, which podman reads as "copy NAME out of the
// server's own environment".
func containerEnvArgs(taskID string, opts SandboxOpts) ([]string, error) {
	var args []string
	// The agent's declared environment first, so the project's own configuration wins a clash on the
	// same name (podman takes the last -e): an install-wide default loses to a project that named the
	// variable itself.
	if opts.AgentSandbox != nil {
		agentArgs, err := types.SandboxEnvArgs(opts.AgentSandbox.Envs)
		if err != nil {
			return nil, fmt.Errorf("agent extension env: %w", err)
		}
		args = append(args, agentArgs...)
		// Values are never logged — they are routinely API keys and tokens.
		for _, e := range opts.AgentSandbox.Envs {
			if e.Key != "" {
				logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("setting agent env %s", e.Key)
			}
		}
	}
	projectArgs, err := types.SandboxEnvArgs(opts.SandboxEnvs)
	if err != nil {
		return nil, fmt.Errorf("project sandbox configuration: %w", err)
	}
	args = append(args, projectArgs...)
	for _, e := range opts.SandboxEnvs {
		if e.Key != "" {
			logging.For(logging.Sandbox).With(logging.TaskID, taskID).Infof("setting sandbox env %s", e.Key)
		}
	}
	return args, nil
}
