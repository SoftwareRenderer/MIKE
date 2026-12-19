package sandboxruntime

// The relay capability probe. The network relay rides on runsc's --network-proxy-path flag; whether this
// host's runsc accepts it is answered once per Runtime, measured on the same binary the containers run
// on, so a refusal names the binary and version an operator can act on. The flag's presence in
// `runsc flags` is judged directly — never a release-date guess: branches and builds differ.

import (
	"fmt"
	"os/exec"
	"strings"

	"mike/pkg/subproc"
)

// networkProxyFlag is the runsc flag the network relay attaches the sandbox's primary interface with.
// The probe looks for the flag itself, with its leading dash, so prose containing the name cannot
// answer for it.
const networkProxyFlag = "-network-proxy-path"

// networkProxyFlagsMaxBytes caps what `runsc flags` output the probe reads. The flag list is well under
// this on current builds; past the cap the answer is unsupported, which is the safe direction.
const networkProxyFlagsMaxBytes = 1 << 20

type networkProxyAnswer struct {
	supported bool
	detail    string
}

// NetworkProxySupported reports whether the runsc this process drives accepts the relay's attach flag.
func (r *Runtime) NetworkProxySupported() bool {
	return r.networkProxy().supported
}

// NetworkProxyDetail names the binary, version and finding behind NetworkProxySupported, for the
// operator-facing refusal and for `make sandbox-probe`.
func (r *Runtime) NetworkProxyDetail() string {
	return r.networkProxy().detail
}

// probeNetworkProxy runs `<path> flags` once and looks for the attach flag. A runsc that does not answer
// at all supports nothing, and the version probe's own error is carried into the detail so one failure
// is reported, not two.
func (r *Runtime) probeNetworkProxy() networkProxyAnswer {
	path := r.RunscPath()
	version, err := r.runscVersion()
	if err != nil {
		return networkProxyAnswer{false, fmt.Sprintf("runsc at %q: %v", path, err)}
	}
	cmd := exec.Command(path, "flags")
	// Same pairing as the version probe: the container-runtime CLI environment and the shared
	// WaitDelay, from the one helper.
	subproc.Bind(cmd, PodmanEnv(), PodmanWaitDelay)
	// CombinedOutput, not Output: runsc prints its flag list on stderr, and stdout alone answers
	// "unsupported" for a runsc that supports the flag.
	out, err := cmd.CombinedOutput()
	if err != nil {
		return networkProxyAnswer{false, fmt.Sprintf("runsc %s at %q does not answer `flags`: %v", version, path, err)}
	}
	if len(out) > networkProxyFlagsMaxBytes {
		out = out[:networkProxyFlagsMaxBytes]
	}
	if !strings.Contains(string(out), networkProxyFlag) {
		return networkProxyAnswer{false, fmt.Sprintf("runsc %s at %q predates the network relay: `runsc flags` has no %s", version, path, networkProxyFlag)}
	}
	return networkProxyAnswer{true, fmt.Sprintf("runsc %s at %q accepts the network relay", version, path)}
}
