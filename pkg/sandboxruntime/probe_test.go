package sandboxruntime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The stub podman answers without a container runtime. HOME is how it records its calls, because the
// podman environment allowlist carries HOME and nothing else a test could set.

// stubPodman points the package's podman at that script and returns the calls file.
func stubPodman(t *testing.T, createOut string, createExit string) string {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("HOME", bin)
	t.Setenv("PATH", bin)
	// GVisorAvailable has to pass before the create is attempted.
	writeStub(t, filepath.Join(bin, "runsc"), "#!/bin/sh\necho 'runsc version stub'\n")
	writeStub(t, filepath.Join(bin, "podman"), `#!/bin/sh
echo "$*" >> "$HOME/calls"
case " $* " in
  *" create "*) printf '%s\n' `+createOut+`; exit `+createExit+` ;;
esac
exit 0
`)
	old := podmanBinary
	podmanBinary = filepath.Join(bin, "podman")
	t.Cleanup(func() { podmanBinary = old })
	return filepath.Join(bin, "calls")
}

func stubCalls(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the stub's calls: %v", err)
	}
	calls := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if calls[0] == "" {
		return nil
	}
	return calls
}

func TestProbeReasonNamesPodmansOwnError(t *testing.T) {
	out := []byte("time=2026-10-12T20:00:00Z level=error msg=\"[graphdriver] prior storage driver overlay failed\"\n" +
		"Error: 'overlay' is not supported over overlayfs, a mount_program is required\n")
	got := probeReason(out)
	if want := "Error: 'overlay' is not supported over overlayfs"; !strings.HasPrefix(got, want) {
		t.Errorf("probeReason = %q, want the bare podman error starting %q", got, want)
	}
}

func TestProbeReasonFallsBackToTheStructuredLine(t *testing.T) {
	got := probeReason([]byte("time=2026-10-12T20:00:00Z level=error msg=\"cgroup mount failed\"\n"))
	if !strings.Contains(got, "cgroup mount failed") {
		t.Errorf("probeReason = %q, want the level=error line", got)
	}
}

func TestProbeReasonClipsAndNamesNothingEmpty(t *testing.T) {
	if got := probeReason(nil); got != "no output" {
		t.Errorf("probeReason(nil) = %q, want %q", got, "no output")
	}
	long := probeReason([]byte(strings.Repeat("x", probeReasonMax*3)))
	if want := probeReasonMax + len("…"); len(long) != want {
		t.Errorf("probeReason clipped to %d bytes, want %d", len(long), want)
	}
}

// runsc and podman both answer and the container still cannot be created: this is the answer that must
// skip the container tests rather than let them fail one by one.
func TestProbeSandboxRefusesAStorageThatWillNotInitialise(t *testing.T) {
	calls := stubPodman(t,
		`'time=2026-10-12T20:00:00Z level=error msg="[graphdriver] prior storage driver overlay failed"' `+
			`"Error: 'overlay' is not supported over overlayfs, a mount_program is required: backing file system is unsupported for this graph driver"`,
		"125")

	err := NewRuntimeWithBoot(Boot{}).ProbeSandbox(t.Context(), "docker.io/library/ubuntu:latest")
	if err == nil {
		t.Fatal("ProbeSandbox = nil on a host whose storage cannot initialise")
	}
	if !strings.Contains(err.Error(), "overlay is not supported") && !strings.Contains(err.Error(), "'overlay' is not supported") {
		t.Errorf("ProbeSandbox error = %q, want podman's storage refusal quoted in it", err)
	}
	for _, call := range stubCalls(t, calls) {
		if strings.Contains(" "+call+" ", " rm ") {
			t.Errorf("the probe removed a container it never created: %q", call)
		}
	}
}

// The store looked the image up and found it absent, which is a missing image, not an unusable sandbox.
func TestProbeSandboxUsableWhenOnlyTheImageIsMissing(t *testing.T) {
	stubPodman(t, `"Error: docker.io/library/ubuntu:latest: image not known"`, "125")

	if err := NewRuntimeWithBoot(Boot{}).ProbeSandbox(t.Context(), "docker.io/library/ubuntu:latest"); err != nil {
		t.Errorf("ProbeSandbox = %v with a missing image, want nil (the sandbox itself worked)", err)
	}
}

// The same create preface the product uses, nothing mounted, and removed whatever the start answered.
func TestProbeSandboxStartsAndRemovesItsOwnContainer(t *testing.T) {
	calls := stubPodman(t, `""`, "0")

	rt := NewRuntimeWithBoot(Boot{})
	if err := rt.ProbeSandbox(t.Context(), "docker.io/library/ubuntu:latest"); err != nil {
		t.Fatalf("ProbeSandbox = %v with a healthy stub, want nil", err)
	}

	var created, started, removed bool
	for _, call := range stubCalls(t, calls) {
		switch line := " " + call + " "; {
		case strings.Contains(line, " create "):
			created = true
			// The probe container runs on the Runtime's own resolved binary — the same pin every
			// container MIKE creates gets — never on podman's own name lookup.
			for _, want := range []string{"--runtime " + rt.RunscPath(), "--cap-drop ALL", "--network none", "--security-opt label=disable", probeContainerPrefix} {
				if !strings.Contains(call, want) {
					t.Errorf("probe create is missing %q: %s", want, call)
				}
			}
			if strings.Contains(call, " -v ") {
				t.Errorf("the probe mounted something: %s", call)
			}
		case strings.Contains(line, " start -a "):
			started = true
		case strings.Contains(line, " rm -f "+probeContainerPrefix):
			removed = true
		}
	}
	if !created || !started || !removed {
		t.Errorf("probe ran created=%v started=%v removed=%v, want all three\n%s",
			created, started, removed, strings.Join(stubCalls(t, calls), "\n"))
	}
}

// A cancelled caller bounds the child, not only its output pipes (AGENTS.md → Known Gaps).
func TestProbeSandboxStopsWhenItsContextIsGone(t *testing.T) {
	stubPodman(t, `""`, "0")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := NewRuntimeWithBoot(Boot{}).ProbeSandbox(ctx, "docker.io/library/ubuntu:latest")
	if err == nil {
		t.Fatal("ProbeSandbox = nil on a cancelled context, want an error")
	}
	if !strings.Contains(err.Error(), "context canceled") {
		t.Errorf("ProbeSandbox error = %q, want it to name the cancellation", err)
	}
}

// TestGVisorAvailable pins the probe both sandbox managers read, so they cannot disagree about a
// broken install. Every row is fail-closed except the last: a PATH with no runsc, a runsc that cannot
// answer `--version`, and a healthy runsc with no podman each report unavailable rather than being
// assumed available — and runsc alone is not enough.
func TestGVisorAvailable(t *testing.T) {
	const healthyRunsc = "#!/bin/sh\necho 'runsc version test'\n"
	const workingPodman = "#!/bin/sh\nexit 0\n"
	for _, tt := range []struct {
		name  string
		stubs map[string]string // the executables PATH holds, and the script each one runs
		want  bool
	}{
		{name: "FalseWithoutRunsc", stubs: nil},
		{name: "FalseWhenVersionCheckFails", stubs: map[string]string{"runsc": "#!/bin/sh\nexit 1\n"}},
		{name: "FalseWithoutPodman", stubs: map[string]string{"runsc": healthyRunsc}},
		{name: "TrueWithRunscAndPodman", stubs: map[string]string{"runsc": healthyRunsc, "podman": workingPodman}, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			names := make([]string, 0, len(tt.stubs))
			for name, script := range tt.stubs {
				writeStub(t, filepath.Join(bin, name), script)
				names = append(names, name)
			}
			t.Setenv("PATH", bin)

			if got := NewRuntimeWithBoot(Boot{}).GVisorAvailable("test"); got != tt.want {
				t.Errorf("GVisorAvailable = %v, want %v with PATH holding %v", got, tt.want, names)
			}
		})
	}
}

// TestRunscVersionParsesTheRelease holds what About prints and what it refuses: the release token out of
// runsc's two-line answer, nothing of the `spec:` line, and "" out of any answer that is not a version
// line.
func TestRunscVersionParsesTheRelease(t *testing.T) {
	for _, tt := range []struct {
		name string
		out  string
		want string
	}{
		{"the two-line answer", "runsc version release-20261109.0\nspec: 1.2.1\n", "release-20261109.0"},
		{"the release alone", "runsc version release-20261109.0\n", "release-20261109.0"},
		{"indented answer", "  runsc version release-20261109.0  \n", "release-20261109.0"},
		{"no version line", "runsc: command not found\n", ""},
		{"a version line naming no release", "runsc version \n", ""},
		{"a release spelled as two words", "runsc version two words\n", ""},
		{"a release holding a tab", "runsc version re\tlease\n", ""},
		{"an empty answer", "", ""},
		{"an answer too long to be a release", "runsc version " + strings.Repeat("x", runscVersionMaxBytes+1), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseRunscVersion(tt.out); got != tt.want {
				t.Errorf("parseRunscVersion(%q) = %q, want %q", tt.out, got, tt.want)
			}
		})
	}
}

// TestRunscVersion: the release the host's runsc answers, and "" for a host with no runsc, a runsc that
// exits non-zero, or one that prints no version line. About prints "Not installed" for that "".
func TestRunscVersion(t *testing.T) {
	for _, tt := range []struct {
		name  string
		stubs map[string]string
		want  string
	}{
		{"no runsc on PATH", nil, ""},
		{"runsc that will not answer", map[string]string{"runsc": "#!/bin/sh\nexit 1\n"}, ""},
		{"runsc that prints no version line", map[string]string{"runsc": "#!/bin/sh\necho 'runsc: nothing to say'\n"}, ""},
		{
			"healthy runsc",
			map[string]string{"runsc": "#!/bin/sh\necho 'runsc version release-20261109.0'\necho 'spec: 1.2.1'\n"},
			"release-20261109.0",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			for name, body := range tt.stubs {
				writeStub(t, filepath.Join(bin, name), body)
			}
			t.Setenv("PATH", bin)

			if got := NewRuntimeWithBoot(Boot{}).RunscVersion(); got != tt.want {
				t.Errorf("RunscVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRunscVersionAsksOnce: a Runtime probes its host once, so the release cannot change under a running
// server, and the availability line the same Runtime logs says the same thing.
func TestRunscVersionAsksOnce(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("HOME", bin)
	t.Setenv("PATH", bin)
	// The stub counts each ask into $HOME/asks.
	writeStub(t, filepath.Join(bin, "runsc"), "#!/bin/sh\necho asked >> \"$HOME/asks\"\necho 'runsc version release-20261109.0'\n")
	writeStub(t, filepath.Join(bin, "podman"), "#!/bin/sh\nexit 0\n")

	rt := NewRuntimeWithBoot(Boot{})
	if got := rt.RunscVersion(); got != "release-20261109.0" {
		t.Fatalf("RunscVersion() = %q, want the release the stub prints", got)
	}
	if !rt.GVisorAvailable("test") {
		t.Fatal("GVisorAvailable = false with a runsc that answered its release")
	}
	asks, err := os.ReadFile(filepath.Join(bin, "asks"))
	if err != nil {
		t.Fatalf("read the ask count: %v", err)
	}
	if n := strings.Count(string(asks), "asked"); n != 1 {
		t.Errorf("runsc was asked %d times, want 1", n)
	}
}

// writeStub creates an executable script at path with the given contents.
func writeStub(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatalf("write stub %s: %v", path, err)
	}
}
