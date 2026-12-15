package extensions

import (
	"mike/backend/types"
)

// The wire shape of one extension row: what a PUT or an install accepts, and what the API
// answers. Nothing here decides a status or reads a request — handlers own that.

// UpdateExtensionRequest is the request body for updating an extension.
type UpdateExtensionRequest struct {
	Version         string            `json:"version,omitempty"`
	Manifest        ExtensionManifest `json:"manifest"`
	Config          map[string]any    `json:"config,omitempty"`
	ContainerConfig ContainerConfig   `json:"container_config"`
	SandboxConfig   SandboxConfig     `json:"sandbox_config"`
}

// InstallExtensionRequest is the request body for installing from registry.
type InstallExtensionRequest struct {
	Name   string `json:"name"`
	Author string `json:"author,omitempty"`
}

// ExtensionResponse is the API response for an extension.
type ExtensionResponse struct {
	ID              string               `json:"id"`
	Name            string               `json:"name"`
	Version         string               `json:"version"`
	Type            string               `json:"type"`
	Manifest        ExtensionManifest    `json:"manifest"`
	Config          map[string]any       `json:"config"`
	ContainerConfig ContainerConfig      `json:"container_config"`
	SandboxConfig   SandboxConfig        `json:"sandbox_config"`
	InstallSource   string               `json:"install_source"`
	ImageRef        string               `json:"image_ref,omitempty"`
	Enabled         bool                 `json:"enabled"`
	Running         bool                 `json:"running"`
	LocalPath       string               `json:"local_path,omitempty"`
	ServedURL       string               `json:"served_url,omitempty"`
	Ports           []types.AssignedPort `json:"ports,omitempty"`
	InstalledAt     string               `json:"installed_at"`
	BuiltAt         string               `json:"built_at"`
	Repo            string               `json:"repo,omitempty"`
	Commit          string               `json:"commit,omitempty"`
	Author          string               `json:"author,omitempty"`
	// Development rows only: the project whose repository this is, which task's bytes are loaded (empty
	// for the repository itself), and whether anything has been loaded at all.
	ProjectID string `json:"project_id,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	Loaded    bool   `json:"loaded"`
}

// ExtensionUpdate describes an available update.
type ExtensionUpdate struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	CurrentVersion   string `json:"current_version"`
	AvailableVersion string `json:"available_version"`
	CurrentCommit    string `json:"current_commit,omitempty"`
	AvailableCommit  string `json:"available_commit,omitempty"`
	// NewPermissions lists the UI permissions the update would newly grant: present in the registry
	// version but not the installed one.
	NewPermissions []string `json:"new_permissions,omitempty"`
	// DomainsAdded is set when the update names a host in `allowed_domains` that the installed
	// manifest does not. Removing a host never sets it.
	DomainsAdded bool `json:"domains_added,omitzero"`
	// Changelog lists the changes newer than the installed commit (oldest to newest), from the
	// extension's published changelog. Empty when no changelog is published, it cannot be fetched, the
	// installed commit is not in it, or the update is not git-pinned.
	Changelog []ChangelogEntry `json:"changelog,omitempty"`
}
