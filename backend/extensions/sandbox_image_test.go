package extensions

// How an extension's container image is decided: the ref a row declares, the Dockerfile beside its
// own files, and the pull a locally built image never needs.
import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"mike/pkg/sandboxruntime"
)

func TestFindLocalDockerfile(t *testing.T) {
	reg := NewRegistryClient()
	sm := NewExtensionSandboxManager(reg, nil, sandboxruntime.Boot{})

	// Build a temp extensions directory with a nested Dockerfile.
	extRoot := t.TempDir()
	dfDir := filepath.Join(extRoot, "sveltejs", "svelte-language-server")
	if err := os.MkdirAll(dfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dfDir, "Dockerfile"), []byte("FROM node:22-alpine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A sibling extension with no Dockerfile does not interfere.
	if err := os.MkdirAll(filepath.Join(extRoot, "some-author", "other-ext"), 0o755); err != nil {
		t.Fatal(err)
	}
	sm.extensionsDir = extRoot

	// Matches by extension name regardless of the author segment.
	got, err := sm.findLocalDockerfile("svelte-language-server")
	if err != nil {
		t.Fatalf("findLocalDockerfile error: %v", err)
	}
	want := filepath.Join(dfDir, "Dockerfile")
	if got != want {
		t.Errorf("findLocalDockerfile = %q, want %q", got, want)
	}

	// No Dockerfile for an unknown extension.
	got, err = sm.findLocalDockerfile("does-not-exist")
	if err != nil {
		t.Fatalf("findLocalDockerfile(unknown) error: %v", err)
	}
	if got != "" {
		t.Errorf("findLocalDockerfile(unknown) = %q, want empty", got)
	}

	// Missing extensions dir returns empty (no error).
	sm.extensionsDir = filepath.Join(t.TempDir(), "nope")
	got, err = sm.findLocalDockerfile("svelte-language-server")
	if err != nil {
		t.Fatalf("findLocalDockerfile(missing dir) error: %v", err)
	}
	if got != "" {
		t.Errorf("findLocalDockerfile(missing dir) = %q, want empty", got)
	}
}

// With --pull=never, a missing image is built, pulled, or reported — never fetched during creation.
// A "localhost/…" ref is a local build and must never be fetched.
func TestPullsMissingRemoteImage(t *testing.T) {
	tests := []struct {
		image string
		want  bool
	}{
		{"docker.io/library/ubuntu:24.04", true},
		{"quay.io/o/r", true},
		{"localhost:5000/team/img:1", true}, // a real registry on a port, not the local one
		{"localhost/sandbox-mike", false},
		{"localhost/kanban-ext-gopls:1.0.0", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := pullsMissingRemoteImage(tc.image); got != tc.want {
			t.Errorf("pullsMissingRemoteImage(%q) = %v, want %v", tc.image, got, tc.want)
		}
	}
}

// A missing local-build ref must not be pulled (podman would retry a registry on this machine) and must
// not pass silently: with no Dockerfile there is nothing to rebuild, so the create would fail later with
// a worse message.
func TestEnsureExtensionImage_LocalBuildIsNeverPulled(t *testing.T) {
	reg := NewRegistryClient()
	sm := NewExtensionSandboxManager(reg, nil, sandboxruntime.Boot{})
	sm.extensionsDir = filepath.Join(t.TempDir(), "extensions")

	ext := &Extension{ID: "ext-no-df", Name: "some-local-build"}
	missing := ExtensionImageRef("some-local-build", "9.9.9")
	err := sm.ensureExtensionImage(ext, missing, "")
	if err == nil {
		t.Fatalf("ensureExtensionImage(%s) = nil, want an error: the image is not there and nothing can build it", missing)
	}
	if strings.Contains(err.Error(), "pull") {
		t.Errorf("ensureExtensionImage(%s) = %v, want no pull attempt — a local build is never pulled", missing, err)
	}
}

// writeInstalledDockerfile puts a Dockerfile where an installed extension's would be, so the sandbox
// can build the image a record is missing.
func writeInstalledDockerfile(t *testing.T, root, author, name string) string {
	t.Helper()
	dir := filepath.Join(root, author, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	path := filepath.Join(dir, "Dockerfile")
	if err := os.WriteFile(path, []byte("FROM alpine:latest\nCOPY sandbox/sandbox-bridge /usr/local/bin/sandbox-bridge\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

func TestExtensionImageSource(t *testing.T) {
	// A short ref is resolved by asking whether this host built that image, which is a fact about the
	// machine's storage and not about this code, so the manager is asked to use a stated store: the
	// one image below is the only thing "built here".
	extDir := t.TempDir()
	writeInstalledDockerfile(t, extDir, "go-team", "gopls")
	sm := NewExtensionSandboxManager(NewRegistryClient(), nil, sandboxruntime.Boot{})
	sm.extensionsDir = extDir
	sm.imageProbe = func(image string) bool {
		return image == "localhost/kanban-ext-gopls:1.0.0"
	}

	tests := []struct {
		name      string
		ext       *Extension
		wantImage string
		wantErr   bool
	}{
		{
			name:      "declared image",
			ext:       &Extension{ID: "e1", Name: "gopls", Version: "0.7.0", ContainerConfig: ContainerConfig{Image: "docker.io/library/gopls:1.5.0"}},
			wantImage: "docker.io/library/gopls:1.5.0",
		},
		{
			name:      "short ref resolved to the local build",
			ext:       &Extension{ID: "e2", Name: "gopls", Version: "0.7.0", ContainerConfig: ContainerConfig{Image: "kanban-ext-gopls:1.0.0"}},
			wantImage: "localhost/kanban-ext-gopls:1.0.0",
		},
		{
			// A short ref that is nobody's local build is a name someone pulled, and docker's
			// reading of it is the one podman would have used.
			name:      "short ref with no local build falls back to docker's registry",
			ext:       &Extension{ID: "e6", Name: "gopls", Version: "0.7.0", ContainerConfig: ContainerConfig{Image: "myuser/img:1"}},
			wantImage: "docker.io/myuser/img:1",
		},
		{
			name:      "no image, Dockerfile installed: derived",
			ext:       &Extension{ID: "e3", Name: "gopls", Version: "0.7.0"},
			wantImage: ExtensionImageRef("gopls", "0.7.0"),
		},
		{
			name:    "no image, no Dockerfile",
			ext:     &Extension{ID: "e4", Name: "no-such-server", Version: "1.0.0"},
			wantErr: true,
		},
		{
			name:    "declared image is not a valid ref",
			ext:     &Extension{ID: "e5", Name: "gopls", Version: "0.7.0", ContainerConfig: ContainerConfig{Image: "-v /etc:/x"}},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			image, dockerfilePath, err := sm.extensionImageSource(tc.ext)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("extensionImageSource() = (%q, %q, nil), want an error", image, dockerfilePath)
				}
				if !strings.Contains(err.Error(), tc.ext.ID) {
					t.Errorf("error %q does not name the extension %q", err, tc.ext.ID)
				}
				return
			}
			if err != nil {
				t.Fatalf("extensionImageSource(): %v", err)
			}
			if image != tc.wantImage {
				t.Errorf("image = %q, want %q", image, tc.wantImage)
			}
			// A derived ref has to say what builds it, or ensureExtensionImage cannot rebuild it.
			if tc.ext.ContainerConfig.Image == "" && dockerfilePath == "" {
				t.Error("a derived image came with no Dockerfile path to build it from")
			}
		})
	}
}

// A row with no image is repaired at create: the ref it needs is derived, the image is built from
// the installed Dockerfile, and the record is updated so the build happens once.
func TestCreate_DerivesAndRecordsTheImageForARowWithNoImage(t *testing.T) {
	extStore := testStore(t)
	installed := &Extension{
		ID: "go-team-gopls-1", Name: "gopls", Author: "go-team", Version: "0.7.0",
		Type: ExtensionTypeLSP, Config: map[string]any{},
	}
	if err := extStore.Create(installed); err != nil {
		t.Fatalf("store Create: %v", err)
	}

	fake := fakePodmanOK(t)
	// Both halves need the bridge: the manager stages it into the container, the registry client stages
	// it into the build context of the image this create derives.
	boot := bridgeBoot(t)
	sm := NewExtensionSandboxManager(NewRegistryClientWithBoot(boot), extStore, boot)
	sm.available = true
	sm.extensionsDir = t.TempDir()
	writeInstalledDockerfile(t, sm.extensionsDir, "go-team", "gopls")
	t.Cleanup(func() { _ = sm.rt.RemoveContainer(ExtensionContainerPrefix + "-" + installed.ID) })

	ext, err := extStore.ExtensionByID(installed.ID)
	if err != nil {
		t.Fatalf("ExtensionByID: %v", err)
	}
	if _, err := sm.Create(ext, nil); err != nil {
		t.Fatalf("Create: %v", err)
	}

	ref := ExtensionImageRef("gopls", "0.7.0")
	var built, created bool
	for _, call := range fake.calls(t) {
		switch {
		case len(call) > 0 && call[0] == "build":
			built = true
			for i, a := range call {
				if a == "-t" && i+1 < len(call) && call[i+1] != ref {
					t.Errorf("build tagged %q, want %q", call[i+1], ref)
				}
			}
		case slices.Contains(call, "create"):
			created = slices.Contains(call, ref)
		}
	}
	if !built {
		t.Errorf("no build was run for the derived image %q", ref)
	}
	if !created {
		t.Errorf("the container was not created from %q", ref)
	}

	stored, err := extStore.ExtensionByID(installed.ID)
	if err != nil {
		t.Fatalf("ExtensionByID after create: %v", err)
	}
	if stored.ImageRef != ref || stored.ContainerConfig.Image != ref {
		t.Errorf("record after repair: image_ref=%q container_config.image=%q, want %q in both",
			stored.ImageRef, stored.ContainerConfig.Image, ref)
	}
}
