package store

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"reflect"
	"time"

	"mike/backend/types"
	"mike/pkg/logging"
)

// CreateProject inserts a new project.
func (s *Store) CreateProject(p *types.Project) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.SandboxMemoryLimit == 0 {
		p.SandboxMemoryLimit = types.DefaultSandboxMemoryLimitMB
	}
	forwardPortsJSON := ""
	if len(p.ForwardPorts) > 0 {
		if b, err := json.Marshal(p.ForwardPorts); err == nil {
			forwardPortsJSON = string(b)
		}
	}
	mountsJSON := ""
	if len(p.SandboxMounts) > 0 {
		if b, err := json.Marshal(p.SandboxMounts); err == nil {
			mountsJSON = string(b)
		}
	}
	envsJSON := ""
	if len(p.SandboxEnvs) > 0 {
		if b, err := json.Marshal(p.SandboxEnvs); err == nil {
			envsJSON = string(b)
		}
	}
	capsJSON := ""
	if len(p.SandboxCapabilities) > 0 {
		if b, err := json.Marshal(p.SandboxCapabilities); err == nil {
			capsJSON = string(b)
		}
	}
	mcpIDsJSON := marshalColumnJSON(p.MCPServerIDs)
	allowlistJSON := marshalColumnJSON(p.SandboxNetworkAllowlist)
	assistedBy := 0
	if p.AssistedByEnabled() {
		assistedBy = 1 // the trailer is stored only where a person asked for it
	}
	_, err := s.db.Exec(
		`INSERT INTO projects (`+projectColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ID, p.Name, p.Path, ptrStr(p.OriginBranch), B2I(p.SandboxEnabled), B2I(p.SandboxNetworkIsolation), ptrStr(p.SandboxImage), ptrStr(p.SandboxDockerfilePath), ptrStr(p.SandboxBuildContext), p.SandboxMemoryLimit, forwardPortsJSON, mountsJSON, envsJSON, capsJSON, allowlistJSON, B2I(p.SandboxNetworkEnforce), assistedBy, ptrStr(p.CommitAssistedByLine), mcpIDsJSON, ptrStr(p.GitAuthorName), ptrStr(p.GitAuthorEmail), B2I(p.Cloned), B2I(p.Initialized), B2I(p.PushInsteadOfMerge), B2I(p.GithubDraftPR), "", p.CreatedAt.Format(time.RFC3339), p.UpdatedAt.Format(time.RFC3339),
	)
	return err
}

// projectColumns lists the projects table columns in the exact order scanProject
// reads them. The two must stay in step: a SELECT built from anything else scans
// wrong values without failing.
const projectColumns = `id, name, path, origin_branch, sandbox_enabled, sandbox_network_isolation, sandbox_image, sandbox_dockerfile_path, sandbox_build_context, sandbox_memory_limit, sandbox_forward_ports, sandbox_mounts, sandbox_envs, sandbox_capabilities, sandbox_network_allowlist, sandbox_network_enforce, commit_assisted_by, commit_assisted_by_line, mcp_server_ids, git_author_name, git_author_email, cloned, initialized, push_instead_of_merge, github_draft_pr, github_token, created_at, updated_at`

// scanProject reads one project row from either a *sql.Row or an *sql.Rows cursor
// and applies the column conventions (NULL-able text columns collapse to "",
// 0/1 integers to bools, JSON columns unmarshal best-effort).
func scanProject(s scanner, p *types.Project) error {
	var originBranch, sandboxImage, sandboxDockerfilePath, buildContext, forwardPortsJSON, mountsJSON, envsJSON, capsJSON, allowlistJSON, mcpIDsJSON, gitAuthorName, gitAuthorEmail, commitAssistedByLine, githubToken sql.NullString
	var sandboxEnabled, sandboxNetworkIsolation, sandboxNetworkEnforce, commitAssistedBy, cloned, initialized, pushInsteadOfMerge, githubDraftPR int
	var createdAt, updatedAt string
	if err := s.Scan(&p.ID, &p.Name, &p.Path, &originBranch, &sandboxEnabled, &sandboxNetworkIsolation, &sandboxImage, &sandboxDockerfilePath, &buildContext, &p.SandboxMemoryLimit, &forwardPortsJSON, &mountsJSON, &envsJSON, &capsJSON, &allowlistJSON, &sandboxNetworkEnforce, &commitAssistedBy, &commitAssistedByLine, &mcpIDsJSON, &gitAuthorName, &gitAuthorEmail, &cloned, &initialized, &pushInsteadOfMerge, &githubDraftPR, &githubToken, &createdAt, &updatedAt); err != nil {
		return err
	}
	p.OriginBranch = originBranch.String
	p.SandboxEnabled = I2B(sandboxEnabled)
	p.SandboxNetworkIsolation = I2B(sandboxNetworkIsolation)
	p.SandboxNetworkEnforce = I2B(sandboxNetworkEnforce)
	p.Cloned = I2B(cloned)
	p.Initialized = I2B(initialized)
	p.PushInsteadOfMerge = I2B(pushInsteadOfMerge)
	p.GithubDraftPR = I2B(githubDraftPR)
	// The sealed text answers one question here and is dropped: only ProjectSecrets opens a token.
	p.GithubTokenSet = githubToken.String != ""
	assistedBy := I2B(commitAssistedBy)
	p.CommitAssistedBy = &assistedBy
	p.SandboxImage = sandboxImage.String
	p.SandboxDockerfilePath = sandboxDockerfilePath.String
	p.SandboxBuildContext = buildContext.String
	p.GitAuthorName = gitAuthorName.String
	p.GitAuthorEmail = gitAuthorEmail.String
	p.CommitAssistedByLine = commitAssistedByLine.String
	scanJSONColumn(forwardPortsJSON, &p.ForwardPorts)
	scanJSONColumn(mountsJSON, &p.SandboxMounts)
	scanJSONColumn(envsJSON, &p.SandboxEnvs)
	scanJSONColumn(capsJSON, &p.SandboxCapabilities)
	scanJSONColumn(allowlistJSON, &p.SandboxNetworkAllowlist)
	scanJSONColumn(mcpIDsJSON, &p.MCPServerIDs)
	p.CreatedAt = scanTime(createdAt)
	p.UpdatedAt = scanTime(updatedAt)
	return nil
}

// Project retrieves a project by ID.
func (s *Store) Project(id string) (*types.Project, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.queryProject(id)
}

// queryProject reads one project. Callers must hold s.mu.
func (s *Store) queryProject(id string) (*types.Project, error) {
	var p types.Project
	err := scanProject(s.db.QueryRow(`SELECT `+projectColumns+` FROM projects WHERE id = ?`, id), &p)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// ListProjects returns all projects ordered by creation time (oldest first).
func (s *Store) ListProjects() ([]types.Project, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT ` + projectColumns + ` FROM projects ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, scanInto(scanProject))
}

// UpdateProject updates a project's name.
func (s *Store) UpdateProject(id string, name string) (*types.Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	_, err := s.db.Exec(`UPDATE projects SET name = ?, updated_at = ? WHERE id = ?`, name, now.Format(time.RFC3339), id)
	if err != nil {
		return nil, err
	}
	p, err := s.queryProject(id)
	return p, err
}

// updateProjectColumn updates a single projects column and bumps updated_at.
// The column name comes from internal call sites only (never user input).
func (s *Store) updateProjectColumn(id, column string, value any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	_, err := s.db.Exec("UPDATE projects SET "+column+" = ?, updated_at = ? WHERE id = ?", value, now.Format(time.RFC3339), id)
	return err
}

// marshalColumnJSON serializes a list value for a JSON column, returning ""
// for empty or nil values (the legacy empty-column convention).
func marshalColumnJSON(v any) string {
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Map {
		if rv.IsNil() || rv.Len() == 0 {
			return ""
		}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// UpdateProjectOriginBranch updates the origin branch for a project.
func (s *Store) UpdateProjectOriginBranch(id string, branch string) error {
	return s.updateProjectColumn(id, "origin_branch", branch)
}

// UpdateProjectSandboxEnabled updates the sandbox_enabled flag for a project.
func (s *Store) UpdateProjectSandboxEnabled(id string, enabled bool) error {
	return s.updateProjectColumn(id, "sandbox_enabled", B2I(enabled))
}

// UpdateProjectSandboxNetworkIsolation updates the sandbox_network_isolation flag for a project.
func (s *Store) UpdateProjectSandboxNetworkIsolation(id string, enabled bool) error {
	return s.updateProjectColumn(id, "sandbox_network_isolation", B2I(enabled))
}

// UpdateProjectSandboxImage updates the sandbox_image for a project.
// An empty image resets the column to NULL (project-level image unset).
func (s *Store) UpdateProjectSandboxImage(id string, image string) error {
	return s.updateProjectColumn(id, "sandbox_image", ptrStr(image))
}

// UpdateProjectSandboxDockerfilePath updates the sandbox_dockerfile_path for a project.
// An empty path resets the column to NULL (Dockerfile build unset).
func (s *Store) UpdateProjectSandboxDockerfilePath(id string, path string) error {
	return s.updateProjectColumn(id, "sandbox_dockerfile_path", ptrStr(path))
}

// UpdateProjectSandboxBuildContext updates the sandbox_build_context for a project. An empty context
// resets the column to NULL, which means "the directory holding the Dockerfile".
func (s *Store) UpdateProjectSandboxBuildContext(id string, context string) error {
	return s.updateProjectColumn(id, "sandbox_build_context", ptrStr(context))
}

// UpdateProjectSandboxMemoryLimit updates the sandbox_memory_limit for a project.
func (s *Store) UpdateProjectSandboxMemoryLimit(id string, limit int) error {
	return s.updateProjectColumn(id, "sandbox_memory_limit", limit)
}

// UpdateProjectSandboxForwardPorts updates the sandbox_forward_ports for a project.
func (s *Store) UpdateProjectSandboxForwardPorts(id string, ports []types.PortForward) error {
	return s.updateProjectColumn(id, "sandbox_forward_ports", marshalColumnJSON(ports))
}

// UpdateProjectSandboxNetworkAllowlist updates the sandbox_network_allowlist for a project. The
// caller stores the normalized list; nil or empty means the container's network is unrestricted.
func (s *Store) UpdateProjectSandboxNetworkAllowlist(id string, rules []types.SandboxNetworkRule) error {
	return s.updateProjectColumn(id, "sandbox_network_allowlist", marshalColumnJSON(rules))
}

// UpdateProjectSandboxNetworkEnforce updates the sandbox_network_enforce switch: whether the stored
// list decides what the container may reach, or only observes it.
func (s *Store) UpdateProjectSandboxNetworkEnforce(id string, enforce bool) error {
	return s.updateProjectColumn(id, "sandbox_network_enforce", B2I(enforce))
}

// UpdateProjectSandboxMounts updates the sandbox_mounts for a project.
func (s *Store) UpdateProjectSandboxMounts(id string, mounts []types.SandboxMount) error {
	return s.updateProjectColumn(id, "sandbox_mounts", marshalColumnJSON(mounts))
}

// UpdateProjectSandboxEnvs updates the sandbox_envs for a project.
func (s *Store) UpdateProjectSandboxEnvs(id string, envs []types.SandboxEnv) error {
	return s.updateProjectColumn(id, "sandbox_envs", marshalColumnJSON(envs))
}

// UpdateProjectSandboxCapabilities updates the sandbox_capabilities for a project.
func (s *Store) UpdateProjectSandboxCapabilities(id string, capabilities []string) error {
	return s.updateProjectColumn(id, "sandbox_capabilities", marshalColumnJSON(capabilities))
}

// UpdateProjectCommitAssistedBy sets whether a project's commit messages carry the "Assisted-by" trailer.
func (s *Store) UpdateProjectCommitAssistedBy(id string, enabled bool) error {
	return s.updateProjectColumn(id, "commit_assisted_by", B2I(enabled))
}

// UpdateProjectCommitAssistedByLine sets the trailer line this project's commits carry. An empty line
// releases the per-model defaults, which is why the column holds NULL rather than "".
func (s *Store) UpdateProjectCommitAssistedByLine(id, line string) error {
	return s.updateProjectColumn(id, "commit_assisted_by_line", ptrStr(line))
}

// UpdateProjectGitAuthorName sets the name this project's commits are authored as. An empty name
// releases the half back to the identity this server was stamped with at boot.
func (s *Store) UpdateProjectGitAuthorName(id, name string) error {
	return s.updateProjectColumn(id, "git_author_name", ptrStr(name))
}

// UpdateProjectGitAuthorEmail sets the email this project's commits are authored as. An empty email
// releases the half back to the identity this server was stamped with at boot.
func (s *Store) UpdateProjectGitAuthorEmail(id, email string) error {
	return s.updateProjectColumn(id, "git_author_email", ptrStr(email))
}

// UpdateProjectMCPServerIDs writes a project's MCP opt-in list. The list is stored whole, so an empty
// slice means "this project enables nothing" rather than "leave what is stored alone".
func (s *Store) UpdateProjectMCPServerIDs(id string, ids []string) error {
	return s.updateProjectColumn(id, "mcp_server_ids", marshalColumnJSON(ids))
}

// UpdateProjectPushInsteadOfMerge sets whether this project publishes a finished task's branch instead of
// merging it into the base branch.
func (s *Store) UpdateProjectPushInsteadOfMerge(id string, enabled bool) error {
	return s.updateProjectColumn(id, "push_instead_of_merge", B2I(enabled))
}

// UpdateProjectGithubDraftPR sets whether a pushed branch also becomes a draft pull request.
func (s *Store) UpdateProjectGithubDraftPR(id string, enabled bool) error {
	return s.updateProjectColumn(id, "github_draft_pr", B2I(enabled))
}

func (s *Store) DeleteProject(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.db.Exec(`DELETE FROM projects WHERE id = ?`, id)
	return err
}

// AllProjectCounts returns task counts grouped by project and status.
// Only counts backlog, in_progress, and review (not done).
func (s *Store) AllProjectCounts() map[string]types.ProjectCounts {
	s.mu.RLock()
	defer s.mu.RUnlock()
	counts := make(map[string]types.ProjectCounts)
	rows, err := s.db.Query(
		`SELECT project_id, status, COUNT(*) FROM tasks WHERE status IN ('backlog', 'in_progress', 'review') GROUP BY project_id, status`,
	)
	if err != nil {
		return counts
	}
	defer rows.Close()
	for rows.Next() {
		var projectID string
		// Typed as Status so the switch below cannot drift from the column values;
		// Scan assigns it through reflection on the underlying string kind.
		var status types.Status
		var count int
		if err := rows.Scan(&projectID, &status, &count); err != nil {
			continue
		}
		c := counts[projectID]
		switch status {
		case types.StatusBacklog:
			c.Backlog = count
		case types.StatusInProgress:
			c.InProgress = count
		case types.StatusReview:
			c.Review = count
		}
		counts[projectID] = c
	}
	// A truncated iteration would under-count a project's badge silently, and the caller
	// cannot re-check these counts.
	if err := rows.Err(); err != nil {
		logging.For(logging.Store).Infof("project task counts incomplete: %v", err)
	}
	return counts
}
