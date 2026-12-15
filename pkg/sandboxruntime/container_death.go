package sandboxruntime

import (
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"
)

// ContainerDeath is how podman remembers that a container ended. It comes from the container record, not
// from its cgroup: the cgroup is gone once the container exits, so the memory controller's oom_kill counter
// reads zero by the time anyone asks what killed it.
type ContainerDeath struct {
	Status     string    // podman's state: "created", "running", "exited", …
	OOMKilled  bool      // the memory controller killed a process in the container
	ExitCode   int       // exit code of the init process; 137 is SIGKILL
	FinishedAt time.Time // when it stopped; zero when podman reported no time
}

// Exited reports whether the container ran and then stopped. A container still in "created" never started,
// so it is not an end to report.
func (d ContainerDeath) Exited() bool { return d.Status == "exited" }

// ContainerDeath answers how the named container ended. found is false when podman knows no such container.
func (r *Runtime) ContainerDeath(name string) (death ContainerDeath, found bool, err error) {
	// The state is asked for as JSON: a plain template prints a time in Go's own layout, which carries
	// spaces and has no stable form.
	out, err := r.PodmanExec("inspect", "-f", "{{json .State}}", name)
	if err != nil {
		if strings.Contains(string(out), "no such object") || strings.Contains(string(out), "no such container") {
			return ContainerDeath{}, false, nil
		}
		return ContainerDeath{}, false, fmt.Errorf("inspect container %s: %w", name, err)
	}
	death, err = parseContainerDeath(string(out))
	if err != nil {
		return ContainerDeath{}, false, err
	}
	return death, true, nil
}

// parseContainerDeath decodes the state podman prints for one container.
func parseContainerDeath(out string) (ContainerDeath, error) {
	var state struct {
		Status     string    `json:"Status"`
		OOMKilled  bool      `json:"OOMKilled"`
		ExitCode   int       `json:"ExitCode"`
		FinishedAt time.Time `json:"FinishedAt"`
	}
	if err := json.Unmarshal([]byte(out), &state); err != nil {
		return ContainerDeath{}, fmt.Errorf("unexpected container inspect output %.120q: %w", out, err)
	}
	return ContainerDeath{
		Status:     state.Status,
		OOMKilled:  state.OOMKilled,
		ExitCode:   state.ExitCode,
		FinishedAt: state.FinishedAt,
	}, nil
}
