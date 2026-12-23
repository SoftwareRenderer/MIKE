package exec

import (
	"errors"
	"testing"
)

func TestAgentStartErrorCode(t *testing.T) {
	t.Parallel()
	if got := agentStartErrorCode(errAgentBinaryNotAvailable); got != "agent_not_available" {
		t.Errorf("agentStartErrorCode(missing binary) = %q, want agent_not_available", got)
	}
	wrapped := errors.New("start agent in container: no such file or directory")
	if got := agentStartErrorCode(wrapped); got != "agent_start_failed" {
		t.Errorf("agentStartErrorCode(other failure) = %q, want agent_start_failed", got)
	}
}
