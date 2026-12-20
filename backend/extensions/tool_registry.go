package extensions

import (
	"mike/backend/types"
	"mike/pkg/logging"
)

// ToolRegistry answers from the stored rows, so enabling an extension or editing its address changes
// the answer with no cache to invalidate. A tool is offered only when a call could succeed.
type ToolRegistry struct {
	store *ExtensionStore
}

// ContributedTool is an offered tool beside the extension and the declaration it came from.
type ContributedTool struct {
	Spec      types.ToolSpec
	Extension *Extension
	Tool      ToolConfig
}

// toolProblem is a tool an enabled extension does not offer, and why. survey returns it beside the
// offered tools; the only reader is tool_registry_test.go, which fails with the reason a tool was
// withheld instead of only its count.
type toolProblem struct {
	Extension string
	Tool      string
	Reason    string
}

// NewToolRegistry answers the offer from the extension table.
func NewToolRegistry(store *ExtensionStore) *ToolRegistry {
	return &ToolRegistry{store: store}
}

// Contributed lists the offered tools, in store order.
func (r *ToolRegistry) Contributed() []ContributedTool {
	offered, _ := r.survey()
	return offered
}

// Lookup only finds tools that are currently offered.
func (r *ToolRegistry) Lookup(name string) (*ContributedTool, bool) {
	offered, _ := r.survey()
	for i := range offered {
		if offered[i].Spec.Name == name {
			return &offered[i], true
		}
	}
	return nil, false
}

// Spec is the definition behind the display name on a tool card.
func (r *ToolRegistry) Spec(name string) (types.ToolSpec, bool) {
	if found, ok := r.Lookup(name); ok {
		return found.Spec, true
	}
	return types.ToolSpec{}, false
}

// NetworkedExtensions are the extensions whose contributed tools reach the network. They run in the
// server process, so a project's network isolation says nothing about them.
func (r *ToolRegistry) NetworkedExtensions() []types.NetworkedExtension {
	offered := r.Contributed()
	if len(offered) == 0 {
		return nil
	}
	var out []types.NetworkedExtension
	at := map[string]int{}
	for _, tool := range offered {
		name := tool.Spec.Extension
		if i, seen := at[name]; seen {
			out[i].Tools = append(out[i].Tools, tool.Spec.Name)
			continue
		}
		display := name
		if shown := tool.Extension.Manifest.DisplayName; shown != "" {
			display = shown
		}
		at[name] = len(out)
		out = append(out, types.NetworkedExtension{
			Name:        name,
			DisplayName: display,
			Tools:       []string{tool.Spec.Name},
		})
	}
	return out
}

// survey skips duplicate tool names because dispatch resolves tools by name.
func (r *ToolRegistry) survey() ([]ContributedTool, []toolProblem) {
	rows, err := r.toolExtensions()
	if err != nil {
		logging.For(logging.Extensions).Warnf("list tool extensions: %v", err)
		return nil, nil
	}
	var (
		offered  []ContributedTool
		problems []toolProblem
		taken    = map[string]bool{}
	)
	report := func(ext *Extension, toolName, reason string) {
		problems = append(problems, toolProblem{Extension: ext.Name, Tool: toolName, Reason: reason})
		logging.For(logging.Extensions).Debugf("extension=%s tool=%s not offered: %s", ext.Name, toolName, reason)
	}

	for i := range rows {
		ext := &rows[i]
		if !ext.Enabled {
			continue
		}
		usable, why := ext.UsableContributedTools()
		if why != nil {
			report(ext, "", why.Error())
		}
		for j := range usable {
			tool := &usable[j]
			switch {
			case types.IsCoreToolName(tool.Name):
				report(ext, tool.Name, "the name belongs to a core tool")
				continue
			case taken[tool.Name]:
				report(ext, tool.Name, "another enabled extension already contributes this name")
				continue
			}
			if reason := unconfiguredReason(ext, tool); reason != "" {
				report(ext, tool.Name, reason)
				continue
			}
			taken[tool.Name] = true
			offered = append(offered, ContributedTool{
				Spec:      toolSpecFor(ext, tool),
				Extension: ext,
				Tool:      *tool,
			})
		}
	}
	return offered, problems
}

func (r *ToolRegistry) toolExtensions() ([]Extension, error) {
	if r == nil || r.store == nil {
		return nil, nil
	}
	return r.store.ExtensionsByType(ExtensionTypeTool)
}

// unconfiguredReason reports why this tool's required origin is not configured, or "" when it is.
func unconfiguredReason(ext *Extension, tool *ToolConfig) string {
	_, problem := tool.configuredOrigin(ext.Config)
	return problem
}

// toolSpecFor builds the definition the provider is given, from the manifest's own words.
func toolSpecFor(ext *Extension, tool *ToolConfig) types.ToolSpec {
	display := tool.DisplayName
	if display == "" {
		display = ext.Manifest.DisplayName
	}
	return types.ToolSpec{
		Name:        tool.Name,
		DisplayName: display,
		Description: tool.Description,
		Parameters:  tool.Parameters,
		Extension:   ext.Name,
	}
}
