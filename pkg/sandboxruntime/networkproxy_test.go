package sandboxruntime

import (
	"path/filepath"
	"strings"
	"testing"
)

// relayStub answers the two questions the relay probe asks: --version prints a release on stdout,
// `flags` prints the flag list on stderr — where runsc really prints it, which is why the probe reads
// both streams.
func relayStub(t *testing.T, withFlag bool) string {
	t.Helper()
	body := "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'runsc version release-TEST'; exit 0; fi\n"
	if withFlag {
		body += "echo '  -network-proxy-path string' >&2\n"
		body += "echo \"\tEXPERIMENTAL. Path of an external SOCK_SEQPACKET Unix domain socket.\" >&2\n"
	}
	body += "echo '  -network value' >&2\n"
	path := filepath.Join(t.TempDir(), "runsc")
	writeStub(t, path, body)
	return path
}

// TestNetworkProxyProbeJudgesTheFlagDirectly: the answer is the flag's presence in `runsc flags`, on
// the pinned binary; the detail always names that binary and its version so a refusal is actionable.
func TestNetworkProxyProbeJudgesTheFlagDirectly(t *testing.T) {
	t.Run("supported", func(t *testing.T) {
		path := relayStub(t, true)
		rt := NewRuntimeWithBoot(Boot{RunscPath: path})
		if !rt.NetworkProxySupported() {
			t.Fatalf("NetworkProxySupported = false: %s", rt.NetworkProxyDetail())
		}
		if d := rt.NetworkProxyDetail(); !strings.Contains(d, path) || !strings.Contains(d, "release-TEST") {
			t.Errorf("detail %q must name the binary and version", d)
		}
	})

	t.Run("an older runsc without the flag", func(t *testing.T) {
		path := relayStub(t, false)
		rt := NewRuntimeWithBoot(Boot{RunscPath: path})
		if rt.NetworkProxySupported() {
			t.Fatal("NetworkProxySupported = true for a stub whose flags lack the attach flag")
		}
		if d := rt.NetworkProxyDetail(); !strings.Contains(d, path) || !strings.Contains(d, networkProxyFlag) {
			t.Errorf("detail %q must name the binary and the missing flag", d)
		}
	})

	t.Run("a runsc that answers nothing supports nothing", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "runsc")
		writeStub(t, path, "#!/bin/sh\nexit 1\n")
		rt := NewRuntimeWithBoot(Boot{RunscPath: path})
		if rt.NetworkProxySupported() {
			t.Fatal("NetworkProxySupported = true for a runsc that does not answer")
		}
		if !strings.Contains(rt.NetworkProxyDetail(), path) {
			t.Errorf("detail %q must name the binary", rt.NetworkProxyDetail())
		}
	})

	t.Run("prose containing the name is not the flag", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "runsc")
		// The flag name appears only inside prose, never as the flag line with its dash.
		writeStub(t, path, "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'runsc version release-TEST'; exit 0; fi\necho 'this build mentions network-proxy-path in a deprecation note' >&2\n")
		rt := NewRuntimeWithBoot(Boot{RunscPath: path})
		if rt.NetworkProxySupported() {
			t.Fatal("prose mentioning the flag name must not answer for the flag")
		}
	})
}
