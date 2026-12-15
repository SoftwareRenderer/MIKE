// Package extensions implements the extension system: agent, LSP and UI extensions -
// their manifests, SQLite records, the registry client that pins them, the gVisor sandbox
// they run in, and the REST API that drives them.
// Privileges come from the manifest and are checked twice: on save/install, and again when
// the sandbox is built (mount_policy.go).
package extensions

import (
	"encoding/json/jsontext"
	"mike/backend/types"
	"strings"
)

// Extension types are the values of Extension.Type. A row carries one, and the lookup that reaches an
// extension's capability reads that column, so a manifest pairing two executing capabilities is refused.
const (
	ExtensionTypeLSP   = "lsp"
	ExtensionTypeUI    = "ui"
	ExtensionTypeCSS   = "css"
	ExtensionTypeAgent = "agent"
	ExtensionTypeLLM   = "llm"
	// ExtensionTypeI18N is a translation pack: a message catalog plus optional translated prompt
	// templates, both static files served from its own directory. It executes nothing, so it gets no
	// sandbox, no mounts, no network and no permissions.
	ExtensionTypeI18N = "i18n"
	// ExtensionTypeTool is a contributed tool. Its logic is data in the manifest, so the core holds no
	// upstream knowledge. It runs in the server process rather than a container, so it pairs with
	// `network` and needs no image.
	ExtensionTypeTool = "tool"
)

// maxExtensionValueBytes caps the size of a single storage value (KiB).
const maxExtensionValueBytes = 64 * 1024

// storageBodyLimit bounds one storage write request. The store refuses a value over
// maxExtensionValueBytes only after decoding it, so this transport ceiling — with room for the
// namespace, the key and the envelope — is what stops a request making the server hold what it sent.
const storageBodyLimit = 4 * maxExtensionValueBytes

// KVEntry is a single key/value pair in an extension's scoped storage.
type KVEntry struct {
	Key       string         `json:"key"`
	Value     jsontext.Value `json:"value"`
	UpdatedAt string         `json:"updated_at"`
}

// Extension is the stored record of one installed extension.
type Extension struct {
	ID              string            `json:"id"`
	Name            string            `json:"name"`
	Author          string            `json:"author,omitempty"`
	Version         string            `json:"version"`
	Type            string            `json:"type"`
	Manifest        ExtensionManifest `json:"manifest"`
	Config          map[string]any    `json:"config"`
	ContainerConfig ContainerConfig   `json:"container_config"`
	SandboxConfig   SandboxConfig     `json:"sandbox_config"`
	InstallSource   string            `json:"install_source"` // "registry", "local", "dev"
	ImageRef        string            `json:"image_ref,omitempty"`
	Enabled         bool              `json:"enabled"`
	InstalledAt     string            `json:"installed_at"`
	BuiltAt         string            `json:"built_at"`
	// The git pin of a registry install. A local or development row records none: its files are the
	// install, or come from a repository that outlives the row.
	Repo   string `json:"repo,omitempty"`
	Commit string `json:"commit,omitempty"`
	Subdir string `json:"subdir,omitempty"`
	// A development row stands beside an authoring repository (docs/extension-authoring.md). These three
	// are its only route to bytes on disk - every directory it loads is derived from them and never from
	// a request - and LoadedDir stays empty until a person loads a version, which is what makes the row
	// inert rather than broken.
	ProjectID string `json:"project_id,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	LoadedDir string `json:"loaded_dir,omitempty"`
	// NetworkAck is the fingerprint of the manifest fields the person last acknowledged for this
	// development row (docs/extension-authoring.md). A load compares it with the fingerprint of the
	// manifest it is about to apply, so a changed declaration has to be asked about again.
	NetworkAck string `json:"network_ack,omitempty"`
}

// SensitiveProperty reports whether the manifest declares this config key to hold a secret.
func (e *Extension) SensitiveProperty(key string) bool {
	if e == nil {
		return false
	}
	return e.Manifest.ConfigSchema.IsSensitive(key)
}

// ContainerConfig says which image an extension's container runs and how it starts.
type ContainerConfig struct {
	Image      string   `json:"image,omitempty"`      // OCI image reference (empty = build from Dockerfile)
	Dockerfile string   `json:"dockerfile,omitempty"` // path within package
	Entrypoint []string `json:"entrypoint,omitempty"`
	WorkingDir string   `json:"working_dir,omitempty"`
}

// SandboxConfig holds the sandbox options for an extension container. It is the same shape as the
// project's SandboxOpts.
type SandboxConfig struct {
	NetworkIsolation bool                 `json:"network_isolation"`
	MemoryLimit      int                  `json:"memory_limit"`
	ForwardPorts     []types.PortForward  `json:"forward_ports,omitempty"`
	Mounts           []types.SandboxMount `json:"mounts,omitempty"`
	Envs             []types.SandboxEnv   `json:"envs,omitempty"`
	Capabilities     []string             `json:"capabilities,omitempty"`

	// Environment declares how to tell whether this server can answer at all in this workspace (a
	// missing dependency root, a cold cache), and which diagnostic codes then mean the server is
	// guessing. Declared and validated only: no code runs the check and no verdict is read.
	Environment *EnvironmentGate `json:"environment,omitzero"`
	// ReloadFiles are workspace-relative paths whose change means the language server has to re-read
	// the project (a go.mod, a lockfile). A server sees no file-watch events through a bind mount, so
	// the turn's changed-file list is what tells the executor.
	ReloadFiles []string `json:"reload_files,omitempty"`
	// Dependency names where this server reads its resolved dependencies from, so the host can
	// supply them without being told where to look. Manifest data.
	Dependency *DependencyCache `json:"dependency_cache,omitzero"`
	// DependencyHostPath is the host directory a person granted for that cache. It lives
	// beside the declaration, not inside it, so the two origins stay distinguishable in the stored
	// record: a manifest declares a path in its own container, a human names a directory on this
	// machine. A manifest carrying it is refused (manifest_validate.go), never merged.
	//
	// It has its own endpoint because an empty value must mean "revoke", which a handler that
	// copies non-empty fields cannot express.
	DependencyHostPath string `json:"dependency_host_path,omitempty"`
}

// DependencyCache is a language server declaring where it looks for resolved dependencies inside its
// own container. It says nothing about the host: which directory fills that path is chosen by a person
// in Settings, and a manifest that carries it is refused rather than stripped.
type DependencyCache struct {
	// ContainerPath is where the cache appears inside the extension's container. Shadowing a path
	// the server keeps its own state in is checked at bind time, where the real paths are known.
	ContainerPath string `json:"container_path"`
	// Env is the variable the server reads the location from: a NAME, never an assignment or a
	// value. The value is always ContainerPath; arbitrary values here would be a second,
	// unvalidated `envs`.
	Env string `json:"env"`
}

// DependencyGrant is the host directory a person granted for this server's cache, or "" when
// there is nothing to bind — a granted path with no declaration, or a declaration nobody
// granted, binds nothing rather than half a configuration. Only a path comes back because the
// mode is not the extension's to choose: this container is the only one that binds the grant,
// and it binds it read-only.
func (sc *SandboxConfig) DependencyGrant() string {
	if sc == nil || sc.DependencyHostPath == "" || sc.Dependency == nil {
		return ""
	}
	return sc.DependencyHostPath
}

// CommandRef is a manifest-declared command. Core never runs it on the host: it
// runs in the extension's own sandbox (EnvironmentGate.Check).
type CommandRef struct {
	Command string   `json:"command"`
	Args    []string `json:"args,omitempty"`
}

// Argv is the command line to run, command first. Returns false when no command
// is declared, so a half-written manifest is skipped instead of run empty.
func (c CommandRef) Argv() ([]string, bool) {
	if strings.TrimSpace(c.Command) == "" {
		return nil, false
	}
	return append([]string{c.Command}, c.Args...), true
}

// EnvironmentGate describes the health check for a language server's workspace,
// and what to do with the noise it produces when the workspace cannot be
// resolved. Codes are opaque strings: core compares them to the diagnostic's
// `code` and knows nothing about what any of them mean.
type EnvironmentGate struct {
	// Check is the declared command that answers whether the workspace resolves. It names a program
	// and its arguments; nothing in core runs it.
	Check CommandRef `json:"check"`
	// SuppressCodes are the diagnostic codes that only mean "I could not load the project", and are
	// the ones a health verdict would withhold.
	SuppressCodes []string `json:"suppress_codes,omitempty"`
	// Note is one sentence shown to a person instead of the suppressed noise.
	Note string `json:"note,omitempty"`
}

// sandboxConfigFromManifest overlays manifest-declared sandbox options onto defaults.
func sandboxConfigFromManifest(m *SandboxConfig) SandboxConfig {
	sc := SandboxConfig{
		NetworkIsolation: true,
		MemoryLimit:      DefaultExtensionMemory,
	}
	if m == nil {
		return sc
	}
	// A limit of 0 means the manifest has no opinion and takes the default, a positive limit is that
	// bound, and a negative limit asks for no bound at all. Only the 0 case is replaced here, so a
	// manifest that declares a limit never loses it to the default.
	if m.MemoryLimit != 0 {
		sc.MemoryLimit = m.MemoryLimit
	}
	sc.Mounts = m.Mounts
	sc.Envs = m.Envs
	sc.ForwardPorts = m.ForwardPorts
	sc.Capabilities = m.Capabilities
	// The gate and the reload list are manifest data, not a person's settings: they travel
	// with the stored record so the runtime can act on them without re-reading the
	// manifest.
	sc.Environment = m.Environment
	sc.ReloadFiles = m.ReloadFiles
	sc.Dependency = m.Dependency
	return sc
}

// RegistryIndex is the top-level registry format.
type RegistryIndex []RegistryEntry

// RegistryEntry describes a single extension available in the registry.
type RegistryEntry struct {
	Name          string        `json:"name"`
	Version       string        `json:"version"`
	Type          string        `json:"type"`
	DisplayName   string        `json:"display_name"`
	Description   string        `json:"description"`
	Author        string        `json:"author"`
	Featured      bool          `json:"featured,omitzero"`
	Homepage      string        `json:"homepage,omitempty"`
	LicenseURL    string        `json:"license_url,omitempty"`
	Image         string        `json:"image,omitempty"`          // OCI image reference
	DockerfileURL string        `json:"dockerfile_url,omitempty"` // URL to Dockerfile
	Capabilities  *Capabilities `json:"capabilities,omitzero"`    // capability config (mirrors manifest)
	Repo          string        `json:"repo,omitempty"`
	Commit        string        `json:"commit,omitempty"`
	Subdir        string        `json:"subdir,omitempty"`
	// LocalPath is the absolute on-disk directory of a filesystem (unpublished)
	// extension, as returned by the local-extensions endpoint.
	LocalPath string `json:"local_path,omitempty"`
	localDir  string
}

// IsLSP returns true if this extension is an LSP extension.
func (e *Extension) IsLSP() bool {
	return e.Type == ExtensionTypeLSP
}

// IsLocalInstalled reports whether the row was installed from a folder on this machine rather than
// from the registry.
func (e *Extension) IsLocalInstalled() bool {
	return e.InstallSource == "local"
}

// mergeManifestSandboxAdditions brings in what a manifest declares that the stored row does not
// have yet — how an update delivers a sandbox declaration the installed commit did not ship.
//
// Everything merged was also editable through PUT /api/extensions/{id}, so the stored value wins
// on a conflict, and the memory limit and network isolation are never touched at all.
func mergeManifestSandboxAdditions(stored SandboxConfig, declared *SandboxConfig) SandboxConfig {
	if declared == nil {
		return stored
	}
	// Copy before appending: the stored slices are shared with the caller's extension record, and
	// an append with spare capacity would write through to it. `before` in the update path is
	// exactly such a copy.
	stored.Envs = append([]types.SandboxEnv(nil), stored.Envs...)
	stored.Mounts = append([]types.SandboxMount(nil), stored.Mounts...)
	stored.ForwardPorts = append([]types.PortForward(nil), stored.ForwardPorts...)
	stored.Capabilities = append([]string(nil), stored.Capabilities...)

	haveEnv := make(map[string]bool, len(stored.Envs))
	for _, e := range stored.Envs {
		haveEnv[e.Key] = true
	}
	for _, e := range declared.Envs {
		if !haveEnv[e.Key] {
			haveEnv[e.Key] = true
			stored.Envs = append(stored.Envs, e)
		}
	}
	haveMount := make(map[string]bool, len(stored.Mounts))
	for _, m := range stored.Mounts {
		haveMount[m.ContainerPath] = true
	}
	for _, m := range declared.Mounts {
		if !haveMount[m.ContainerPath] {
			haveMount[m.ContainerPath] = true
			stored.Mounts = append(stored.Mounts, m)
		}
	}
	havePort := make(map[int]bool, len(stored.ForwardPorts))
	for _, p := range stored.ForwardPorts {
		havePort[p.ContainerPort] = true
	}
	for _, p := range declared.ForwardPorts {
		if !havePort[p.ContainerPort] {
			havePort[p.ContainerPort] = true
			stored.ForwardPorts = append(stored.ForwardPorts, p)
		}
	}
	haveCap := make(map[string]bool, len(stored.Capabilities))
	for _, c := range stored.Capabilities {
		haveCap[c] = true
	}
	for _, c := range declared.Capabilities {
		if !haveCap[c] {
			haveCap[c] = true
			stored.Capabilities = append(stored.Capabilities, c)
		}
	}
	// These three are the manifest's own declarations, not lists a person adds to: a new manifest
	// replaces them. Merging them additively would keep acting on the previous commit's gate and
	// reload list forever, and a manifest that deliberately dropped one would keep it.
	stored.Environment = declared.Environment
	stored.ReloadFiles = declared.ReloadFiles
	stored.Dependency = declared.Dependency
	return stored
}
