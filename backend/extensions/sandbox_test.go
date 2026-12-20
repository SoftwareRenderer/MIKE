package extensions

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"mike/backend/types"
	"mike/pkg/sandboxruntime"
)

func TestSanitizeContainerID(t *testing.T) {
	tests := []struct {
		input   string
		want    string
		wantErr bool
	}{
		{"ext-1", "ext-1", false},
		{"my_extension", "my_extension", false},
		{"my.extension", "my.extension", false},
		{"my.extension-1", "my.extension-1", false},
		{"my@extension", "my-extension", false}, // @ replaced with -
		{"my extension", "my-extension", false}, // space replaced with -
		{"---invalid---", "invalid", false},     // leading/trailing special chars trimmed
		{"-start-with-dash", "start-with-dash", false},
		{"_start-with-underscore", "start-with-underscore", false},
		{".start-with-dot", "start-with-dot", false},
		{"", "", true},
		{"---", "", true},
		{"___", "", true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := sandboxruntime.NewRuntimeWithBoot(sandboxruntime.Boot{}).SanitizeID(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("sandboxruntime.NewRuntimeWithBoot(sandboxruntime.Boot{}).SanitizeID(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
				return
			}
			if got != tt.want {
				t.Errorf("sandboxruntime.NewRuntimeWithBoot(sandboxruntime.Boot{}).SanitizeID(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// withBridge points an already-built manager's runtime at the committed bridge. A manager that creates
// a real container needs it — the bridge is staged into that container — and the path is a boot
// decision, so it is carried by the Runtime rather than read from the environment at use time.
func withBridge(sm *ExtensionSandboxManager, path string) {
	sm.rt = sandboxruntime.NewRuntimeWithBoot(sandboxruntime.Boot{AgentPath: path})
}

func TestCreate_RejectsLeadingDashImage(t *testing.T) {
	reg := NewRegistryClient()
	sm := NewExtensionSandboxManager(reg, nil, sandboxruntime.Boot{})
	sm.available = true
	_, filename, _, _ := runtime.Caller(0)
	projectRoot := filepath.Join(filepath.Dir(filename), "..", "..")
	bridgePath := filepath.Join(projectRoot, "sandbox", "sandbox-bridge")
	withBridge(sm, bridgePath)

	ext := &Extension{
		ID: "test-dash-image",
		ContainerConfig: ContainerConfig{
			Image: "-v /etc/passwd:/tmp/host",
		},
	}

	_, err := sm.Create(ext, nil)
	if err == nil {
		t.Fatal("Create() with leading-dash image should return error")
	}
	if !strings.Contains(err.Error(), "unusable image") {
		t.Errorf("Create() error = %v, want error containing 'unusable image'", err)
	}
	// Refused before the container exists, not after.
	if exists, _ := sm.rt.ContainerExists(ExtensionContainerPrefix + "-test-dash-image"); exists {
		t.Error("Create() created a container for a rejected image")
	}
}

// No default image: an extension that names none and ships no Dockerfile is refused by name, and no
// container is created.
func TestCreate_RefusesExtensionWithNoImageAndNoDockerfile(t *testing.T) {
	reg := NewRegistryClient()
	sm := NewExtensionSandboxManager(reg, nil, sandboxruntime.Boot{})
	sm.available = true
	sm.extensionsDir = filepath.Join(t.TempDir(), "extensions") // installed, but no Dockerfile in it
	_, filename, _, _ := runtime.Caller(0)
	projectRoot := filepath.Join(filepath.Dir(filename), "..", "..")
	withBridge(sm, filepath.Join(projectRoot, "sandbox", "sandbox-bridge"))

	ext := &Extension{ID: "test-no-image", Name: "no-such-language-server", Version: "1.0.0"}
	_, err := sm.Create(ext, nil)
	if err == nil {
		t.Fatal("Create() with no image and no Dockerfile = nil, want an error naming what the extension lacks")
	}
	for _, want := range []string{"test-no-image", "no container image", "Dockerfile"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Create() error = %v, want it to name %q", err, want)
		}
	}
	if exists, _ := sm.rt.ContainerExists(ExtensionContainerPrefix + "-test-no-image"); exists {
		t.Error("Create() created a container for an extension with no image")
	}
}

func TestCreate_RejectsShellInjectionImage(t *testing.T) {
	reg := NewRegistryClient()
	sm := NewExtensionSandboxManager(reg, nil, sandboxruntime.Boot{})
	sm.available = true
	_, filename, _, _ := runtime.Caller(0)
	projectRoot := filepath.Join(filepath.Dir(filename), "..", "..")
	bridgePath := filepath.Join(projectRoot, "sandbox", "sandbox-bridge")
	withBridge(sm, bridgePath)

	tests := []struct {
		name  string
		image string
	}{
		{"shell substitution", "$(rm -rf /)"},
		{"semicolon injection", "ubuntu:latest; rm -rf /"},
		{"pipe injection", "ubuntu | cat /etc/passwd"},
		{"backtick injection", "ubun`whoami`t"},
		{"space in image", "ubuntu latest"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ext := &Extension{
				ID: "test-injection-image",
				ContainerConfig: ContainerConfig{
					Image: tt.image,
				},
			}
			_, err := sm.Create(ext, nil)
			if err == nil {
				t.Fatalf("Create() with image %q should return error", tt.image)
			}
			if !strings.Contains(err.Error(), "unusable image") {
				t.Errorf("Create() error = %v, want error containing 'unusable image'", err)
			}
			if exists, _ := sm.rt.ContainerExists(ExtensionContainerPrefix + "-test-injection-image"); exists {
				t.Errorf("Create() created a container for the rejected image %q", tt.image)
			}
		})
	}
}

// hasArg reports whether the given flag (with its value as a following arg) is
// present in the create args. Returns false if the flag is the last element or
// the value does not immediately follow.
func hasArgPair(args []string, flag, value string) bool {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag && args[i+1] == value {
			return true
		}
	}
	return false
}

func TestBuildExtensionCreateArgs_AlwaysNetworkIsolated(t *testing.T) {
	// Extension sandboxes must NEVER have network access, regardless of the
	// network_isolation preference in the config.
	for _, name := range []string{"isolated", "not_isolated"} {
		t.Run(name, func(t *testing.T) {
			ext := &Extension{
				ID:   "ext-network-test",
				Name: name,
				SandboxConfig: SandboxConfig{
					NetworkIsolation: name == "isolated",
				},
			}
			args, _ := buildExtensionCreateArgs(ext, "kanban-ext-ext-network-test", "ubuntu:latest", "runsc", nil, nil)
			if !hasArgPair(args, "--network", "none") {
				t.Errorf("args missing --network none (NetworkIsolation=%v): %v", ext.SandboxConfig.NetworkIsolation, args)
			}
		})
	}
}

func TestBuildExtensionCreateArgs_EntrypointAndImage(t *testing.T) {
	// The empty `--entrypoint` the shared preface carries is what makes this command run: an image
	// with its own ENTRYPOINT (alpine/git -> ["git"]) would read the keep-alive as a subcommand and exit.
	ext := &Extension{ID: "ext-entry-test"}
	args, _ := buildExtensionCreateArgs(ext, "kanban-ext-ext-entry-test", "my-custom-image:v1", "runsc", nil, nil)

	if !slices.Contains(args, "my-custom-image:v1") {
		t.Error("args missing image reference")
	}
	if !slices.Contains(args, "chmod +x /sandbox-bridge && sleep infinity") {
		t.Error("args missing sleep infinity entrypoint")
	}
}

// An extension sandbox must never pull during `podman create`. `--pull=never` is a create flag, so
// it comes after `create` and before the image reference.
func TestBuildExtensionCreateArgs_NeverPullsImplicitly(t *testing.T) {
	ext := &Extension{ID: "ext-pull-test"}
	image := ExtensionImageRef("gopls", "1.0.0")
	args, _ := buildExtensionCreateArgs(ext, "kanban-ext-ext-pull-test", image, "runsc", nil, nil)

	if !hasArgPair(args, "--pull", "never") {
		t.Fatalf("args missing --pull never: %v", args)
	}
	createAt, pullAt, imageAt := -1, -1, -1
	for i, a := range args {
		switch a {
		case "create":
			if createAt == -1 {
				createAt = i
			}
		case "--pull":
			pullAt = i
		case image:
			imageAt = i
		}
	}
	if createAt == -1 || pullAt == -1 || imageAt == -1 {
		t.Fatalf("args missing create/--pull/image: %v", args)
	}
	if pullAt < createAt {
		t.Errorf("--pull at %d precedes `create` at %d — podman would read it as a global flag: %v", pullAt, createAt, args)
	}
	if imageAt < pullAt {
		t.Errorf("image ref at %d precedes --pull at %d: %v", imageAt, pullAt, args)
	}
}

func TestBuildExtensionCreateArgs_MountsProjectsReadOnly(t *testing.T) {
	ext := &Extension{ID: "ext-mount-test"}
	projectMounts := map[string]string{
		"/host/proj-a": "/mnt/proj-a",
		"/host/proj-b": "/mnt/proj-b",
	}
	args, mounted := buildExtensionCreateArgs(ext, "kanban-ext-ext-mount-test", "ubuntu:latest", "runsc", projectMounts, nil)

	for _, m := range []string{"/host/proj-a:/mnt/proj-a:rprivate,ro", "/host/proj-b:/mnt/proj-b:rprivate,ro"} {
		if !slices.Contains(args, m) {
			t.Errorf("args missing read-only project mount %q: %v", m, args)
		}
	}

	// mountedProjects is sorted for deterministic comparison.
	if len(mounted) != 2 || mounted[0] != "/host/proj-a" || mounted[1] != "/host/proj-b" {
		t.Errorf("mountedProjects = %v, want sorted [proj-a proj-b]", mounted)
	}
}

func TestBuildExtensionCreateArgs_MemoryLimit(t *testing.T) {
	t.Run("zero limit omits the memory flag", func(t *testing.T) {
		// Default (unset) sandbox config = 0 = no limit.
		ext := &Extension{ID: "ext-mem-zero"}
		args, _ := buildExtensionCreateArgs(ext, "kanban-ext-ext-mem-zero", "ubuntu:latest", "runsc", nil, nil)
		if slices.Contains(args, "--memory") {
			t.Errorf("args should not set --memory for a 0 (no-limit) sandbox: %v", args)
		}
	})

	t.Run("negative limit is clamped to no limit", func(t *testing.T) {
		ext := &Extension{ID: "ext-mem-neg", SandboxConfig: SandboxConfig{MemoryLimit: -64}}
		args, _ := buildExtensionCreateArgs(ext, "kanban-ext-ext-mem-neg", "ubuntu:latest", "runsc", nil, nil)
		if slices.Contains(args, "--memory") {
			t.Errorf("args should not set --memory for a negative limit: %v", args)
		}
	})

	t.Run("positive limit sets the memory flag", func(t *testing.T) {
		ext := &Extension{ID: "ext-mem-set", SandboxConfig: SandboxConfig{MemoryLimit: 512}}
		args, _ := buildExtensionCreateArgs(ext, "kanban-ext-ext-mem-set", "ubuntu:latest", "runsc", nil, nil)
		if !hasArgPair(args, "--memory", "512M") {
			t.Errorf("args missing --memory 512M: %v", args)
		}
	})
}

// ─── MemoryStats ──────────────────────────────────────────────────────────

// flagValues returns the value of every occurrence of a flag in a create arg list, in order.
func flagValues(args []string, flag string) []string {
	var out []string
	for i := 0; i < len(args)-1; i++ {
		if args[i] == flag {
			out = append(out, args[i+1])
		}
	}
	return out
}

// mountSpecs returns the value of every "-v" argument in a create arg list.
func mountSpecs(args []string) []string { return flagValues(args, "-v") }

// capAdds returns the value of every "--cap-add" argument.
func capAdds(args []string) []string { return flagValues(args, "--cap-add") }

// TestBuildExtensionCreateArgs_RejectedMountsNeverReachPodman: a mount the write paths would refuse —
// persisted before validation existed, or from a manifest — must never become a container argument.
func TestBuildExtensionCreateArgs_RejectedMountsNeverReachPodman(t *testing.T) {
	allowed := t.TempDir()
	inside := filepath.Join(allowed, "node_modules")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(allowed, "escape")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("symlinks unavailable: %v", err)
	}
	policy := newMountPolicy([]string{allowed})

	ext := func(mounts ...types.SandboxMount) *Extension {
		return &Extension{ID: "ext-mount-reject", SandboxConfig: SandboxConfig{Mounts: mounts}}
	}

	t.Run("an allowed mount is emitted", func(t *testing.T) {
		args, _ := buildExtensionCreateArgs(ext(types.SandboxMount{
			HostPath: inside, ContainerPath: "/workspace/node_modules", Mode: "ro",
		}), "kanban-ext-ext-mount-reject", "ubuntu:latest", "runsc", nil, policy)
		if !slices.Contains(mountSpecs(args), inside+":/workspace/node_modules:rprivate,ro") {
			t.Errorf("expected the valid mount in %v", mountSpecs(args))
		}
	})

	t.Run("an rw mount keeps its mode", func(t *testing.T) {
		args, _ := buildExtensionCreateArgs(ext(types.SandboxMount{
			HostPath: inside, ContainerPath: "/workspace/node_modules", Mode: "rw",
		}), "kanban-ext-ext-mount-reject", "ubuntu:latest", "runsc", nil, policy)
		if !slices.Contains(mountSpecs(args), inside+":/workspace/node_modules:rprivate,rw") {
			t.Errorf("expected the rw mount in %v", mountSpecs(args))
		}
	})

	rejected := map[string][]types.SandboxMount{
		"host path outside the allowlist": {{HostPath: outside, ContainerPath: "/etc-passwd", Mode: "rw"}},
		"host root itself":                {{HostPath: "/", ContainerPath: "/host", Mode: "rw"}},
		"'..' in the host path":           {{HostPath: allowed + "/../etc", ContainerPath: "/etc", Mode: "ro"}},
		"symlink out of the allowlist":    {{HostPath: filepath.Join(link, "secret"), ContainerPath: "/secret", Mode: "ro"}},
		"relative host path":              {{HostPath: "node_modules", ContainerPath: "/nm", Mode: "ro"}},
		"':' in the container path":       {{HostPath: inside, ContainerPath: "/workspace:/host:rprivate,rw", Mode: "ro"}},
		"',' in the container path":       {{HostPath: inside, ContainerPath: "/workspace,rw", Mode: "ro"}},
		"'..' in the container path":      {{HostPath: inside, ContainerPath: "/workspace/../../etc", Mode: "ro"}},
	}
	for name, mounts := range rejected {
		t.Run(name, func(t *testing.T) {
			args, _ := buildExtensionCreateArgs(ext(mounts...), "kanban-ext-ext-mount-reject", "ubuntu:latest", "runsc", nil, policy)
			if specs := mountSpecs(args); len(specs) != 0 {
				t.Errorf("rejected mount leaked into create args: %v", specs)
			}
		})
	}

	// A mode outside ro/rw can never reach podman either: the spec is assembled
	// from a literal, so an unexpected mode is clamped to read-only (least
	// privilege) instead of being appended verbatim.
	t.Run("an unexpected mount mode is clamped to read-only", func(t *testing.T) {
		args, _ := buildExtensionCreateArgs(ext(types.SandboxMount{
			HostPath: inside, ContainerPath: "/nm", Mode: "rw,noexec",
		}), "kanban-ext-ext-mount-reject", "ubuntu:latest", "runsc", nil, policy)
		specs := mountSpecs(args)
		if len(specs) != 1 || specs[0] != inside+":/nm:rprivate,ro" {
			t.Errorf("specs = %v, want the mount clamped to rprivate,ro", specs)
		}
	})

	t.Run("one bad mount does not drop the good ones", func(t *testing.T) {
		args, _ := buildExtensionCreateArgs(ext(
			types.SandboxMount{HostPath: "/", ContainerPath: "/host", Mode: "rw"},
			types.SandboxMount{HostPath: inside, ContainerPath: "/workspace/node_modules", Mode: "ro"},
		), "kanban-ext-ext-mount-reject", "ubuntu:latest", "runsc", nil, policy)
		specs := mountSpecs(args)
		if len(specs) != 1 || specs[0] != inside+":/workspace/node_modules:rprivate,ro" {
			t.Errorf("specs = %v, want only the valid mount", specs)
		}
	})

	t.Run("no policy means no custom mount", func(t *testing.T) {
		args, _ := buildExtensionCreateArgs(ext(types.SandboxMount{
			HostPath: inside, ContainerPath: "/workspace/node_modules", Mode: "ro",
		}), "kanban-ext-ext-mount-reject", "ubuntu:latest", "runsc", nil, nil)
		if specs := mountSpecs(args); len(specs) != 0 {
			t.Errorf("a nil policy must permit nothing, got %v", specs)
		}
	})
}

// TestBuildExtensionCreateArgs_CapabilityPosture: capability names are not refused, so what this pins
// is the pairing every grant relies on — a manifest's request lands on a command line that runs the
// container under gVisor from a full --cap-drop ALL, and only a value that would arrive as an
// *argument* is skipped.
func TestBuildExtensionCreateArgs_CapabilityPosture(t *testing.T) {
	requested := []string{
		"CHOWN", "NET_RAW", "SYS_ADMIN", "SYS_PTRACE", "DAC_OVERRIDE",
		"MKNOD", "SETUID", "LINUX_IMMUTABLE", "cap_sys_nice", "fowner",
	}
	ext := &Extension{ID: "ext-cap-posture", SandboxConfig: SandboxConfig{Capabilities: requested}}
	args, _ := buildExtensionCreateArgs(ext, "kanban-ext-ext-cap-posture", "ubuntu:latest", "runsc", nil, nil)

	// The safety of granting any of those is the runtime's, not the name's.
	if err := sandboxruntime.GVisorIsolationForCaps(args); err != nil {
		t.Errorf("capabilities are being granted to a container that is not isolated as they assume: %v\nargs = %v", err, args)
	}
	// And the grant must land after the drop, or it re-adds onto itself.
	added, dropped := -1, -1
	for i, a := range args {
		if a == "--cap-add" && added < 0 {
			added = i
		}
		if a == "--cap-drop" {
			dropped = i
		}
	}
	if added < dropped {
		t.Errorf("--cap-add (idx %d) must follow --cap-drop ALL (idx %d): %v", added, dropped, args)
	}
	if got := capAdds(args); len(got) != len(requested) {
		t.Errorf("cap-add list = %v, want every requested name %v", got, requested)
	}

	// What is still refused, runtime aside: anything that is not one plain name. A
	// "--privileged" or a second word reaches podman as an argument, and no runtime
	// makes that safe.
	for _, bad := range []string{"-v", "--privileged", "SYS_ADMIN ALL", "SYS_ADMIN,ALL", "SYS;ADMIN", ""} {
		ext := &Extension{ID: "ext-cap-posture", SandboxConfig: SandboxConfig{Capabilities: []string{"CHOWN", bad}}}
		args, _ := buildExtensionCreateArgs(ext, "kanban-ext-ext-cap-posture", "ubuntu:latest", "runsc", nil, nil)
		if got := capAdds(args); len(got) != 1 || got[0] != "CHOWN" {
			t.Errorf("capability %q reached the argument list: %v", bad, got)
		}
	}
}

// sharedPrefaceDiff names the first argument at which args stops matching the shared gVisor
// preface, and "" when it matches. backend/sandbox holds the same check for its builder: the two
// command lines share the posture byte for byte and this is what fails the day one of them
// re-inlines it.
func sharedPrefaceDiff(args []string, containerName string) string {
	preface := sandboxruntime.GVisorCreateArgs(containerName, "runsc", "")
	for i, want := range preface {
		if i >= len(args) {
			return fmt.Sprintf("args end before the shared preface does (arg %d, %q)", i, want)
		}
		if args[i] != want {
			return fmt.Sprintf("arg %d = %q, the shared preface says %q", i, args[i], want)
		}
	}
	return ""
}

// TestBuildExtensionCreateArgsBeginWithTheSharedPreface: the extension sandbox's posture is the one
// in pkg/sandboxruntime, not a copy of it — AppendCapabilities refuses a capability grant onto
// anything else, so a drifted copy here would leave every extension whose manifest asks for a
// capability running without it.
func TestBuildExtensionCreateArgsBeginWithTheSharedPreface(t *testing.T) {
	const name = "kanban-ext-ext-preface"
	ext := &Extension{ID: "ext-preface", SandboxConfig: SandboxConfig{Capabilities: []string{"CHOWN"}}}
	args, _ := buildExtensionCreateArgs(ext, name, "ubuntu:latest", "runsc", nil, nil)
	if diff := sharedPrefaceDiff(args, name); diff != "" {
		t.Errorf("the extension builder no longer begins with the shared preface: %s\nargs = %v", diff, args)
	}
	if len(args) <= len(sandboxruntime.GVisorCreateArgs(name, "runsc", "")) {
		t.Errorf("an extension sandbox adds no argument of its own (network): %v", args)
	}
}
