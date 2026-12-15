package extensions

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"unicode/utf8"

	"mike/backend/fsutil"
	"mike/backend/prompts"
	"mike/backend/types"
	"mike/pkg/sandboxruntime"
)

// Manifest validation refuses a malformed syntax profile or a duplicated file type at install,
// rather than storing it and degrading afterwards.

// ExtensionManifest is what an extension's own files declare about it: text from the registry or
// from an authoring repository, never a grant from a person.
type ExtensionManifest struct {
	DisplayName  string        `json:"display_name"`
	Description  string        `json:"description"`
	Author       string        `json:"author"`
	Homepage     string        `json:"homepage,omitempty"`
	LicenseURL   string        `json:"license_url,omitempty"`
	Version      string        `json:"version"`
	Priority     int           `json:"priority"` // loading order: lower values load first (default 0)
	ConfigSchema *ConfigSchema `json:"config_schema,omitzero"`
	Capabilities *Capabilities `json:"capabilities,omitzero"`
	Image        string        `json:"image,omitempty"`
}

// Capabilities groups the functional capabilities an extension provides. Its nil-safe accessors keep
// their Get prefix: the bare noun is the field's name, so an unprefixed getter would collide with it.
type Capabilities struct {
	LSP     *LSPConfig     `json:"lsp,omitzero"`
	UI      *UIConfig      `json:"ui,omitzero"`
	CSS     *CSSConfig     `json:"css,omitzero"`
	Agent   *AgentConfig   `json:"agent,omitzero"`
	Network *NetworkConfig `json:"network,omitzero"` // server-side network capability
	LLM     *LLMConfig     `json:"llm,omitzero"`     // provider request adaptation
	I18N    *I18NConfig    `json:"i18n,omitzero"`    // data-only translation pack (UI catalog + prompt templates)
	// Declaring tools makes the extension's type `tool`, and that column is how the executor finds the
	// row, so a manifest pairing tools with another executing capability is refused.
	Tools []ToolConfig `json:"tools,omitzero"`
}

// GetLSP returns the LSP capability, or nil when the manifest declares none.
func (c *Capabilities) GetLSP() *LSPConfig {
	if c == nil {
		return nil
	}
	return c.LSP
}

// GetAgent returns the agent capability, or nil when the manifest declares none.
func (c *Capabilities) GetAgent() *AgentConfig {
	if c == nil {
		return nil
	}
	return c.Agent
}

// GetNetwork returns the network capability, or nil when the manifest declares none.
func (c *Capabilities) GetNetwork() *NetworkConfig {
	if c == nil {
		return nil
	}
	return c.Network
}

// GetLLM returns the LLM capability, or nil when the manifest declares none.
func (c *Capabilities) GetLLM() *LLMConfig {
	if c == nil {
		return nil
	}
	return c.LLM
}

// GetI18N returns the translation-pack capability, or nil when the manifest declares none.
func (c *Capabilities) GetI18N() *I18NConfig {
	if c == nil {
		return nil
	}
	return c.I18N
}

// GetCSS returns the global-stylesheet capability, or nil when the manifest declares none.
func (c *Capabilities) GetCSS() *CSSConfig {
	if c == nil {
		return nil
	}
	return c.CSS
}

// GetUI returns the UI capability, or nil when the manifest declares none.
func (c *Capabilities) GetUI() *UIConfig {
	if c == nil {
		return nil
	}
	return c.UI
}

// GetTools returns the contributed tool declarations, or nil when the manifest declares none.
func (c *Capabilities) GetTools() []ToolConfig {
	if c == nil {
		return nil
	}
	return c.Tools
}

// I18NConfig declares a translation pack: translated interface strings plus an optional overlay of
// translated prompt templates, both inside the extension's own directory. A pack is read as data,
// so it gets no sandbox, no mounts, no network and no permissions; a manifest pairing i18n with any
// other capability is refused (`validateI18N()`). The active language is whichever pack is enabled,
// so there is no language field to keep in sync.
type I18NConfig struct {
	// Locale is a bare BCP-47 language subtag — "zh", "fr", "ko" — not a full locale tag: one pack is
	// one language, and that spelling is what the registry index and a browser's `navigator.language`
	// agree on. `validateLocale()` refuses "zh-CN" rather than guess which of zh-CN and zh-TW a reader
	// wants. Core holds no language names; this value travels verbatim.
	Locale string `json:"locale"`
	// MessagesURL is the message catalog, relative to the extension's own directory, and required: the
	// catalog is the pack. A URL with a scheme is refused — a translation reaches every screen, so it
	// is never fetched from a host the person never chose. The frontend resolves it as a css pack's
	// `css_url` is.
	MessagesURL string `json:"messages_url"`
	// PromptsDir optionally names a directory of translated prompt templates inside the pack,
	// same containment rules as the catalog. Checked at install, read by ActiveI18N's consumer
	// (the server-side prompt locale), not by the UI.
	PromptsDir string `json:"prompts_dir,omitempty"`
}

// LLMConfig declares the request-adaptation capability: the extension ships provider mappings in a
// file of its own directory (MappingsFile, default "mappings.json") that translate MIKE's
// OpenAI-compatible LLM requests into a provider's own format.
type LLMConfig struct {
	MappingsFile string `json:"mappings_file,omitempty"`
}

// NetworkConfig declares the server-side network capability. An extension must declare it to reach
// the proxy endpoint. A header template may hold {{property_name}} placeholders, which resolve from
// the extension's configuration at request time.
type NetworkConfig struct {
	AllowedDomains []string          `json:"allowed_domains,omitempty"` // whitelist of domains the proxy may contact
	Headers        map[string]string `json:"headers,omitempty"`         // header templates (e.g. "Authorization": "token {{github_token}}")
}

// LSPConfig declares the language server an extension runs and the file types that reach it.
type LSPConfig struct {
	Command string   `json:"command,omitempty"`
	Args    []string `json:"args,omitempty"`
	// FileTypes says which files this extension owns and what its server calls each one. A
	// per-file language id is what the shape is for: tsserver parses .tsx differently from .ts
	// and mis-parses the file for good when handed the coarse id.
	FileTypes []LSPFileType `json:"file_types,omitempty"`
	// Syntax holds the named highlighting profiles the file types refer to — data, never code.
	Syntax             map[string]SyntaxSpec `json:"syntax,omitempty"`
	Language           string                `json:"language,omitempty"`
	InitParamsOverride map[string]any        `json:"initParamsOverride,omitempty"`
	// EditorEnabled gates the browser's LSP features (diagnostics, completions, go-to-definition,
	// hover) and is not a highlighting gate. The server only stores and serves it:
	// extension-manager.getEditorLSPExtensions feeds the editor's LSP connection, so there is no
	// server-side reader. It is independent of ToolCallsEnabled.
	EditorEnabled *bool `json:"editor_enabled,omitzero"`
	// ToolCallsEnabled gates the agent's LSP tools (references, definition, rename, hover).
	// `toolCallsOffered()` holds the default for a manifest that leaves it out.
	ToolCallsEnabled *bool `json:"tool_calls_enabled,omitzero"`
	// ChatDiagnosticsEnabled gates the turn-boundary pass that hands the files a turn edited to their
	// language server. `IsChatDiagnosticsEnabled()` holds its default, which is off.
	ChatDiagnosticsEnabled *bool `json:"chat_diagnostics_enabled,omitzero"`
	// Sandbox declares the container's default mounts, envs and memory.
	Sandbox *SandboxConfig `json:"sandbox,omitzero"`
}

// toolCallsOffered reports whether a tool_calls_enabled flag lets the agent's tools run. The flag
// is optional, and the default for a manifest that leaves it out is to run them.
func toolCallsOffered(flag *bool) bool {
	return flag == nil || *flag
}

// IsToolCallsEnabled reports whether the agent may use this extension's LSP tools.
func (c *LSPConfig) IsToolCallsEnabled() bool {
	return c == nil || toolCallsOffered(c.ToolCallsEnabled)
}

// IsChatDiagnosticsEnabled returns true when the post-edit diagnostics pass may use this
// extension's server. Defaults to false: an extension that never declared the field is asked
// for nothing, and Settings writes the flag when a person opts in.
func (c *LSPConfig) IsChatDiagnosticsEnabled() bool {
	return c != nil && c.ChatDiagnosticsEnabled != nil && *c.ChatDiagnosticsEnabled
}

// LSPFileType is one file type an LSP extension owns.
type LSPFileType struct {
	// Extension is a bare lowercase suffix — "ts", not ".ts".
	Extension string `json:"extension"`
	// LanguageID is what `textDocument/didOpen` carries for this file type, which is not the
	// manifest language: "typescriptreact" for .tsx, "typescript" for .ts.
	LanguageID string `json:"language_id"`
	// Label is the human name for the editor's status bar ("TypeScript JSX").
	Label string `json:"label,omitempty"`
	// Syntax names the SyntaxSpec that highlights this file type; empty means fallback or plain text.
	Syntax string `json:"syntax,omitempty"`
}

// SyntaxSpec declares a grammar as data; the core turns it into a stream grammar and a bracket folder.
type SyntaxSpec struct {
	LineComment string `json:"line_comment,omitempty"`
	// LineComments are extra line-comment markers where a language has more than one (PHP: "//" and "#").
	LineComments []string      `json:"line_comments,omitempty"`
	BlockComment *CommentToken `json:"block_comment,omitzero"`
	Strings      []StringToken `json:"strings,omitempty"`
	// Pairs are the brackets, and the input to the generic fold provider.
	Pairs     []CommentToken `json:"pairs,omitempty"`
	Keywords  []string       `json:"keywords,omitempty"`
	Types     []string       `json:"types,omitempty"`
	Constants []string       `json:"constants,omitempty"`
	Builtins  []string       `json:"builtins,omitempty"`
	Numbers   bool           `json:"numbers,omitzero"`
	Region    *CommentToken  `json:"region,omitzero"`
	// CapitalizedTypes colors an identifier whose first letter is upper-case as a type name — Go's
	// exported `ChatMessage`, a JS class. Pointer because the answer defaults to true when the manifest
	// says nothing, and a plain bool with omitempty would drop an author's explicit false on the way
	// back out and hand the browser the default instead of the refusal.
	CapitalizedTypes *bool `json:"capitalized_types,omitzero"`
	// CallAsFunction colors a name applied to arguments (`name(`) as a function name. Same default.
	CallAsFunction *bool `json:"call_as_function,omitzero"`
}

// CommentToken is an open/close delimiter pair: a block comment, a bracket pair or a region marker.
type CommentToken struct {
	Open  string `json:"open"`
	Close string `json:"close"`
}

// StringToken is one string form: its quote (one character, or that character repeated), whether
// it honours backslash escapes, and whether it may span lines.
type StringToken struct {
	Quote     string `json:"quote"`
	Escapes   bool   `json:"escapes,omitzero"`
	Multiline bool   `json:"multiline,omitzero"`
}

// FileSuffix normalizes a path or file name to the bare lowercase suffix file types match on.
func FileSuffix(name string) string {
	base := name
	if _, afterDir, hasDir := strings.CutLast(name, "/"); hasDir {
		base = afterDir
	}
	stem, suffix, hasDot := strings.CutLast(base, ".")
	if !hasDot || stem == "" || suffix == "" {
		return ""
	}
	return strings.ToLower(suffix)
}

// fileTypeFor resolves the declared file type for a path.
func (c *LSPConfig) fileTypeFor(name string) *LSPFileType {
	if c == nil {
		return nil
	}
	suffix := FileSuffix(name)
	for i := range c.FileTypes {
		if suffix != "" && c.FileTypes[i].Extension == suffix {
			return &c.FileTypes[i]
		}
	}
	// A file named after the language ("go") reaches its server.
	if c.Language != "" && strings.EqualFold(baseName(name), c.Language) {
		for i := range c.FileTypes {
			if c.FileTypes[i].LanguageID == c.Language {
				return &c.FileTypes[i]
			}
		}
	}
	return nil
}

// MatchesFile reports whether this extension serves the file.
func (c *LSPConfig) MatchesFile(name string) bool { return c.fileTypeFor(name) != nil }

// LanguageIDFor is the languageId to put on a document notification for this file, falling back to
// the manifest language when no file type claims it.
func (c *LSPConfig) LanguageIDFor(name string) string {
	if c == nil {
		return ""
	}
	if ft := c.fileTypeFor(name); ft != nil && ft.LanguageID != "" {
		return ft.LanguageID
	}
	return c.Language
}

func baseName(name string) string {
	if _, base, hasDir := strings.CutLast(name, "/"); hasDir {
		return base
	}
	return name
}

// UIConfig declares where a UI extension mounts, what it asks the host to let it do, and which file
// suffixes it renders.
type UIConfig struct {
	// InjectionPoints lists the UI injection points the extension targets
	// (e.g. "createTask", "taskCard"). The entry page is always index.html
	// in the extension's own directory, so there is no module URL to declare.
	InjectionPoints []string `json:"injection_points,omitempty"`
	// Permissions lists the fully-qualified capability names (e.g.
	// "createTask.description.insertText") the extension requests. The host
	// grants only the intersection of these and the supported catalog.
	Permissions []string `json:"permissions,omitempty"`
	// FileSuffixes are the file suffixes this extension renders, lowercase and without a leading dot
	// ("stl"). An enabled row's list is what the byte kind of GET /api/fs/read accepts as its grant; a
	// suffix in a request is not. See UIConfig.Validate.
	FileSuffixes []string `json:"file_suffixes,omitempty"`
}

// CSSConfig declares a global stylesheet: the whole of a css extension, which has no injection points.
type CSSConfig struct {
	CSSURL string `json:"css_url,omitempty"` // global stylesheet URL (relative to server root)
}

// ToolConfig is one tool as an extension declares it. The shape is data and nothing here names a
// provider: the manifest spells out the path, the parameters and the answer field names.
type ToolConfig struct {
	// Never a core tool's name: the model would call it and never reach the core tool.
	Name        string `json:"name"`
	DisplayName string `json:"display_name,omitempty"`
	// The tool's only route to the model: a contributed tool ships no prompt text.
	Description string `json:"description"`
	// Only an object schema with declared properties: every `{{args.<name>}}` must name one.
	Parameters map[string]any `json:"parameters,omitempty"`
	Request    ToolRequest    `json:"request"`
	Response   ToolResponse   `json:"response"`
	// Withholds this tool from the agent while the extension stays installed.
	ToolCallsEnabled *bool `json:"tool_calls_enabled,omitzero"`
}

// IsToolCallsEnabled reports whether the agent may call this tool.
func (t *ToolConfig) IsToolCallsEnabled() bool {
	return t == nil || toolCallsOffered(t.ToolCallsEnabled)
}

// ToolRequest asks the upstream something. Its origin comes only from the configuration
// (`validateURLTemplate()`), so a person can point an extension at their own instance and the
// manifest cannot choose a different peer.
type ToolRequest struct {
	// GET (default) or POST; a POST sends the declared Query entries as a form body.
	Method string `json:"method,omitempty"`
	// A template beginning with the `{{config.<key>}}` of a property declared `type: "url"`.
	URL   string            `json:"url"`
	Query map[string]string `json:"query,omitempty"`
	// Bounds one upstream round trip. Zero is the default, not no timeout.
	TimeoutSeconds int `json:"timeout_seconds,omitzero"`
}

// ToolField is one line of a rendered result: the label the agent sees and the key it reads.
type ToolField struct {
	Label string `json:"label"`
	// A dotted path inside one result item ("title", "parsed_url").
	Key string `json:"key"`
}

// ToolResponse says where the results are in the upstream's JSON and what to show from each one.
type ToolResponse struct {
	Results string `json:"results"`
	// Rendered in declaration order, so an answer's shape never depends on map iteration.
	Fields []ToolField `json:"fields"`
	Total  string      `json:"total,omitempty"`
	// Always capped, whatever the manifest asks: the answer spends the model's context.
	MaxResults      int `json:"max_results,omitzero"`
	MaxSnippetChars int `json:"max_snippet_chars,omitzero"`
}

// AgentConfig declares the agent adapter: a WASM module in the extension's directory handles every
// protocol detail.
type AgentConfig struct {
	WasmModule   string              `json:"wasm_module,omitempty"`  // path to WASM adapter module (relative to extension dir)
	Description  string              `json:"description,omitempty"`  // short description shown in provider card (markdown)
	SetupInfo    string              `json:"setup_info,omitempty"`   // setup instructions shown in provider card (markdown, newline-separated items)
	ConfigSchema *ConfigSchema       `json:"config_schema,omitzero"` // user-configurable options
	Sandbox      *types.AgentSandbox `json:"sandbox,omitzero"`       // default mounts and envs for sandbox containers
}

// ResolveSandboxTemplates returns a copy of Sandbox whose {{property_name}} templates are resolved
// against ConfigSchema defaults.
func (a *AgentConfig) ResolveSandboxTemplates(schema *ConfigSchema) *types.AgentSandbox {
	if a == nil || a.Sandbox == nil {
		return nil
	}
	sb := types.AgentSandbox{
		Mounts: make([]types.SandboxMount, len(a.Sandbox.Mounts)),
		Envs:   make([]types.SandboxEnv, len(a.Sandbox.Envs)),
	}
	copy(sb.Mounts, a.Sandbox.Mounts)
	copy(sb.Envs, a.Sandbox.Envs)
	if schema == nil {
		return &sb
	}
	for i := range sb.Mounts {
		sb.Mounts[i].HostPath = schema.resolveTemplate(sb.Mounts[i].HostPath)
		sb.Mounts[i].ContainerPath = schema.resolveTemplate(sb.Mounts[i].ContainerPath)
		sb.Mounts[i].Mode = schema.resolveTemplate(sb.Mounts[i].Mode)
	}
	for i := range sb.Envs {
		sb.Envs[i].Key = schema.resolveTemplate(sb.Envs[i].Key)
		sb.Envs[i].Value = schema.resolveTemplate(sb.Envs[i].Value)
	}
	return &sb
}

// resolveTemplate resolves a {{property_name[]}} template to the first element of a ConfigSchema
// array property. The pattern is {property_key}_{field}[] — {{sandbox_mount_host_path[]}} is
// sandbox_mount[0].host_path — and an unmatched value comes back unchanged.
func (s *ConfigSchema) resolveTemplate(value string) string {
	if len(value) < 5 || value[0] != '{' || value[1] != '{' || value[len(value)-1] != '}' || value[len(value)-2] != '}' {
		return value
	}
	propName := value[2 : len(value)-2]
	const arraySuffix = "[]"
	if !strings.HasSuffix(propName, arraySuffix) {
		return value
	}
	propName = strings.TrimSuffix(propName, arraySuffix)

	for _, prop := range s.Properties {
		arr, ok := prop.Default.([]any)
		if !ok || len(arr) == 0 {
			continue
		}
		first, ok := arr[0].(map[string]any)
		if !ok {
			continue
		}
		prefix := prop.Key + "_"
		if strings.HasPrefix(propName, prefix) {
			field := propName[len(prefix):]
			if v, ok := first[field]; ok {
				if str, ok := v.(string); ok {
					return str
				}
			}
		}
	}

	return value
}

// resolvedSandboxManifest returns a copy of the manifest with its {{...}} placeholders resolved.
// The saved record keeps them.
func resolvedSandboxManifest(m ExtensionManifest) ExtensionManifest {
	agent := m.Capabilities.GetAgent()
	if agent == nil || agent.Sandbox == nil {
		return m
	}
	resolvedAgent := *agent
	resolvedAgent.Sandbox = agent.ResolveSandboxTemplates(m.ConfigSchema)
	caps := *m.Capabilities
	caps.Agent = &resolvedAgent
	m.Capabilities = &caps
	return m
}

// ConfigSchema is the JSON Schema subset rendered as a form. Properties is an array to keep
// manifest.json's insertion order.
type ConfigSchema struct {
	Properties []SchemaProp `json:"properties,omitempty"`
}

// UnmarshalJSON accepts properties as either a JSON object — the standard JSON Schema shape, whose
// keys are property names — or a JSON array, the internal representation.
func (s *ConfigSchema) UnmarshalJSON(data []byte) error {
	var raw struct {
		Properties jsontext.Value `json:"properties,omitempty"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}

	if len(raw.Properties) == 0 {
		return nil
	}

	var propsMap map[string]SchemaProp
	if err := json.Unmarshal(raw.Properties, &propsMap); err == nil {
		s.Properties = make([]SchemaProp, 0, len(propsMap))
		for key, prop := range propsMap {
			prop.Key = key
			s.Properties = append(s.Properties, prop)
		}
		// Sort by key for deterministic order
		slices.SortFunc(s.Properties, func(a, b SchemaProp) int { return cmp.Compare(a.Key, b.Key) })
		return nil
	}

	return json.Unmarshal(raw.Properties, &s.Properties)
}

// Property returns the SchemaProp with the given key, or nil if not found.
func (s *ConfigSchema) Property(key string) *SchemaProp {
	if s == nil {
		return nil
	}
	for i := range s.Properties {
		if s.Properties[i].Key == key {
			return &s.Properties[i]
		}
	}
	return nil
}

// choiceAnswersPublicly reports whether a stored value is one the manifest publishes itself. The list
// is public, so the value is no secret and the form has to be able to show which one was chosen. A
// value the list does not declare is masked like any other.
func (s *ConfigSchema) choiceAnswersPublicly(key string, value any) bool {
	p := s.Property(key)
	if !p.isChoice() {
		return false
	}
	text, ok := value.(string)
	return ok && p.holdsChoice(text)
}

// IsSensitive reports whether this schema declares the key to hold a secret. A key it does not list,
// or no schema at all, declares none.
func (s *ConfigSchema) IsSensitive(key string) bool {
	prop := s.Property(key)
	return prop != nil && prop.Sensitive
}

// SchemaTypeURL marks a config property whose value is an address a person typed. It is the only kind of
// value that grants a network peer: a contributed tool may contact only the origin stored in a property of
// this type (see validateURLTemplate), so such a property carries no default and the editor shows an empty
// field.
const SchemaTypeURL = "url"

// SchemaProp describes a single property in a config schema.
type SchemaProp struct {
	Key         string   `json:"key"`
	Type        string   `json:"type"`
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Default     any      `json:"default,omitzero"`
	Minimum     *float64 `json:"minimum,omitzero"`
	Maximum     *float64 `json:"maximum,omitzero"`
	Enum        []any    `json:"enum,omitempty"`
	Sensitive   bool     `json:"sensitive,omitzero"` // if true, value is encrypted at rest
}

// lspSandboxFromManifest returns the LSP capability's sandbox config, or nil.
func lspSandboxFromManifest(m *ExtensionManifest) *SandboxConfig {
	if m == nil || m.Capabilities == nil || m.Capabilities.LSP == nil {
		return nil
	}
	return m.Capabilities.LSP.Sandbox
}

// sanitizeURL returns raw unchanged only for an http or https URL, and the empty string otherwise,
// so a javascript: or data: URL never reaches an href attribute.
func sanitizeURL(raw string) string {
	if raw == "" {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	switch parsed.Scheme {
	case "http", "https":
		return raw
	default:
		return ""
	}
}

// sanitizeManifestURLs validates and sanitizes all URL fields in a manifest.
// Mutates the manifest in place, clearing any disallowed URLs.
func sanitizeManifestURLs(m *ExtensionManifest) {
	if m == nil {
		return
	}
	m.Homepage = sanitizeURL(m.Homepage)
	m.LicenseURL = sanitizeURL(m.LicenseURL)
}

// Validate checks an extension's file types and syntax profiles. A bad manifest
// is never persisted; it is rejected on install, update and PUT.
func (c *LSPConfig) Validate() error {
	if c == nil {
		return nil
	}
	if len(c.FileTypes) == 0 {
		return errors.New("capabilities.lsp.file_types must declare at least one file type")
	}

	seen := map[string]bool{}
	for i, ft := range c.FileTypes {
		where := fmt.Sprintf("capabilities.lsp.file_types[%d]", i)
		if ft.Extension == "" {
			return fmt.Errorf("%s.extension is empty", where)
		}
		if strings.HasPrefix(ft.Extension, ".") {
			return fmt.Errorf("%s.extension %q must not start with a dot", where, ft.Extension)
		}
		if strings.ContainsAny(ft.Extension, "./\\ ") {
			return fmt.Errorf("%s.extension %q must be a bare suffix (no dot, slash or space)", where, ft.Extension)
		}
		if ft.Extension != strings.ToLower(ft.Extension) {
			return fmt.Errorf("%s.extension %q must be lowercase — file suffixes are matched lowercased", where, ft.Extension)
		}
		if ft.LanguageID == "" {
			return fmt.Errorf("%s.language_id is empty (the language server is told this as the document languageId)", where)
		}
		// Lowercase is the LSP convention; a capitalized id reads as a broken server, not a bad manifest.
		if ft.LanguageID != strings.ToLower(ft.LanguageID) {
			return fmt.Errorf("%s.language_id %q must be lowercase", where, ft.LanguageID)
		}
		if seen[ft.Extension] {
			return fmt.Errorf("%s.extension %q is declared twice", where, ft.Extension)
		}
		seen[ft.Extension] = true

		if ft.Syntax != "" {
			if _, ok := c.Syntax[ft.Syntax]; !ok {
				return fmt.Errorf("%s.syntax %q names no profile in capabilities.lsp.syntax", where, ft.Syntax)
			}
		}
	}

	for name, spec := range c.Syntax {
		if err := spec.Validate(); err != nil {
			return fmt.Errorf("capabilities.lsp.syntax.%s: %w", name, err)
		}
	}

	// The sandbox block is checked here, where a manifest is refused, rather than stored and worked
	// around at every start.
	if c.Sandbox != nil {
		// The host directory is a grant a person gives, never text a manifest carries: a manifest declares
		// where the server looks inside its own container and reaches nothing on this machine. Nothing here
		// derives from a container path either, so a manifest cannot name a host directory by omission.
		if c.Sandbox.DependencyHostPath != "" {
			return fmt.Errorf("capabilities.lsp.sandbox.dependency_host_path is a grant the user applies under Settings -> Extensions and may not come from a manifest (got %q)", c.Sandbox.DependencyHostPath)
		}
		if err := c.Sandbox.Dependency.Validate(); err != nil {
			return fmt.Errorf("capabilities.lsp.sandbox.dependency_cache: %w", err)
		}
		if err := validateReloadFiles(c.Sandbox.ReloadFiles); err != nil {
			return fmt.Errorf("capabilities.lsp.sandbox.reload_files: %w", err)
		}
		if err := c.Sandbox.Environment.Validate(); err != nil {
			return fmt.Errorf("capabilities.lsp.sandbox.environment: %w", err)
		}
	}
	return nil
}

// envName is a shell variable name: the only thing a manifest may name in dependency_cache.env. An
// assignment or a value with a metacharacter is refused here, and the value is not the manifest's to give.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Validate checks a declared dependency location. It checks the declaration, never whether some
// host directory exists: that is a person's setting and the runtime's business, and a manifest
// cannot be held to a machine it does not run on.
func (d *DependencyCache) Validate() error {
	if d == nil {
		return nil
	}
	if strings.TrimSpace(d.ContainerPath) == "" {
		return errors.New("container_path is required (where this server reads its dependencies from)")
	}
	if err := sandboxruntime.ValidateContainerPath(d.ContainerPath); err != nil {
		return err
	}
	if !envName.MatchString(d.Env) {
		return fmt.Errorf("env %q is not a variable name — letters, digits and underscore, not starting with a digit", d.Env)
	}
	// The cache is always mounted read-only, and a server that cannot write where it believes its state
	// lives publishes nothing about a file it cannot load. Refusing the location here gives a message a
	// person can act on, rather than an unmounted cache at every container start.
	//
	// A manifest that still carries `read_only` validates and the key is ignored: registry pins point at
	// commits whose manifests have it, so refusing the key would fail an install that asks for nothing.
	if ShadowsToolState(d.ContainerPath) {
		return fmt.Errorf("container_path %q covers the server's own writable state (the container's tmpfs or its user's .cache) — point it at a location the server only reads from", d.ContainerPath)
	}
	return nil
}

// validateReloadFiles checks the paths that trigger a server recycle. A path that escapes the
// workspace or names the whole tree would recycle the server on every turn of every project.
func validateReloadFiles(files []string) error {
	for _, f := range files {
		trimmed := strings.TrimSpace(f)
		if trimmed == "" {
			return errors.New("an entry is blank")
		}
		if strings.HasPrefix(trimmed, "/") {
			return fmt.Errorf("%q is absolute — these are workspace-relative paths", trimmed)
		}
		if strings.Contains(trimmed, "\\") {
			return fmt.Errorf("%q must use '/' separators", trimmed)
		}
		for _, seg := range strings.Split(trimmed, "/") {
			if seg == ".." {
				return fmt.Errorf("%q must not contain '..'", trimmed)
			}
		}
	}
	return nil
}

// Validate checks the environment gate. A gate whose check names no command is a health check that
// answers nothing, and storing one leaves the silence this field exists to prevent.
func (g *EnvironmentGate) Validate() error {
	if g == nil {
		return nil
	}
	if _, ok := g.Check.Argv(); !ok {
		return errors.New("check.command is empty — declare the command that answers whether this server can resolve the workspace, or omit environment entirely")
	}
	for _, code := range g.SuppressCodes {
		if strings.TrimSpace(code) == "" {
			return errors.New("suppress_codes contains a blank entry")
		}
	}
	return nil
}

// declaresNames reports whether the profile asks for the shape rules: a called name is a function, an
// upper-case name is a type. Only an explicit true counts — a profile whose only declaration is
// `capitalized_types: false` declares nothing, and `Validate()` refuses it.
func (s SyntaxSpec) declaresNames() bool {
	return (s.CapitalizedTypes != nil && *s.CapitalizedTypes) || (s.CallAsFunction != nil && *s.CallAsFunction)
}

// Validate checks one syntax profile; the grammar builder cannot guess what a half-declared
// delimiter meant.
func (s SyntaxSpec) Validate() error {
	if s.LineComment == "" && len(s.LineComments) == 0 && s.BlockComment == nil && len(s.Strings) == 0 && len(s.Pairs) == 0 &&
		len(s.Keywords) == 0 && len(s.Types) == 0 && len(s.Constants) == 0 && len(s.Builtins) == 0 && !s.Numbers && !s.declaresNames() {
		return errors.New("declares nothing to tokenize — at least one of line_comment, block_comment, strings, pairs, keywords, types, constants, builtins, numbers, capitalized_types or call_as_function is required")
	}
	for i, marker := range s.LineComments {
		if strings.TrimSpace(marker) == "" {
			return fmt.Errorf("line_comments[%d] is empty", i)
		}
		if marker == s.LineComment {
			return fmt.Errorf("line_comments[%d] %q repeats line_comment — one marker needs declaring once", i, marker)
		}
	}
	if s.BlockComment != nil {
		if err := validatePair("block_comment", *s.BlockComment); err != nil {
			return err
		}
	}
	if s.Region != nil {
		if s.Region.Open == "" || s.Region.Close == "" {
			return fmt.Errorf("region needs both open and end markers (got open=%q close=%q)", s.Region.Open, s.Region.Close)
		}
	}
	seenQuote := map[string]bool{}
	for i, str := range s.Strings {
		n := utf8.RuneCountInString(str.Quote)
		if n < 1 || n > 3 {
			// One character, or that character repeated; longer is a delimiter, not a quote.
			return fmt.Errorf("strings[%d].quote %q must be 1 to 3 characters", i, str.Quote)
		}
		if strings.TrimSpace(str.Quote) != str.Quote || strings.ContainsAny(str.Quote, "\r\n\t") {
			return fmt.Errorf("strings[%d].quote %q must not contain whitespace", i, str.Quote)
		}
		for _, r := range str.Quote {
			if r != rune([]rune(str.Quote)[0]) {
				return fmt.Errorf("strings[%d].quote %q must be one character repeated (a quote, not a sequence)", i, str.Quote)
			}
		}
		if seenQuote[str.Quote] {
			return fmt.Errorf("strings[%d].quote %q is declared twice", i, str.Quote)
		}
		seenQuote[str.Quote] = true
	}
	for i, pair := range s.Pairs {
		if err := validatePair(fmt.Sprintf("pairs[%d]", i), pair); err != nil {
			return err
		}
		if utf8.RuneCountInString(pair.Open) != 1 || utf8.RuneCountInString(pair.Close) != 1 {
			// The fold provider pairs single characters, so a multi-character opener would fold the wrong range.
			return fmt.Errorf("pairs[%d] must be single characters (got %q/%q)", i, pair.Open, pair.Close)
		}
	}
	for _, words := range []struct {
		name  string
		items []string
	}{
		{"keywords", s.Keywords}, {"types", s.Types}, {"constants", s.Constants}, {"builtins", s.Builtins},
	} {
		for i, w := range words.items {
			if strings.TrimSpace(w) == "" {
				return fmt.Errorf("%s[%d] is empty", words.name, i)
			}
			if strings.ContainsAny(w, " \t\n") {
				return fmt.Errorf("%s[%d] %q must be a single word — words are matched whole", words.name, i, w)
			}
		}
	}
	return nil
}

// --- Translation packs (capabilities.i18n) -------------------------------------
//
// A pack is data: two paths inside its own directory and a language tag. Everything that makes that
// promise true is checked here, where the manifest is refused, because the alternative is a pack that
// fails in the browser (a catalog that will not parse), in the next executor turn (a template that will
// not compile), or in the host (a path that resolved somewhere else).

// langSubtag is a bare BCP-47 language subtag: 2-3 letters for a primary subtag ("zh", "fr"), 5-8
// for an extended one. Nothing may follow it — see `validateLocale()` for why the region form is
// refused rather than reduced.
var langSubtag = regexp.MustCompile(`^(?:[a-z]{2,3}|[a-z]{5,8})$`)

// externalRef is any reference carrying a scheme ("https:", "data:", "file:"). It is the same
// shape the browser-side asset resolver rejects, so a pack cannot point the UI at a host by
// spelling its path in one of the two ways a browser would follow.
var externalRef = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*:`)

// Validate checks a translation pack's declaration shape. The files it points at are the caller's
// business — see `validateI18N()`, which checks both once the pack is on disk.
func (c *I18NConfig) Validate() error {
	if c == nil {
		return nil
	}
	if err := validateLocale(c.Locale); err != nil {
		return err
	}
	if err := validateAssetRelPath("capabilities.i18n.messages_url", c.MessagesURL, true); err != nil {
		return err
	}
	return validateAssetRelPath("capabilities.i18n.prompts_dir", c.PromptsDir, false)
}

// Validate checks a css pack's declaration shape. `css_url` is the one manifest field the browser
// resolves before any of this package can run: the theme stylesheet is put in a <link> and, because
// it must be right on the first frame, into the storage the pre-paint script in index.html reads.
// The same refusals the i18n paths get apply here for the same reason.
func (c *CSSConfig) Validate() error {
	if c == nil {
		return nil
	}
	return validateAssetRelPath("capabilities.css.css_url", c.CSSURL, true)
}

// Validate checks a UI extension's declaration shape. file_suffixes is the one manifest field that
// grants a read, so a value that could name a path or escape the lowercase comparison is refused here
// rather than honoured later.
func (c *UIConfig) Validate() error {
	if c == nil {
		return nil
	}
	seen := map[string]bool{}
	for i, suffix := range c.FileSuffixes {
		where := fmt.Sprintf("capabilities.ui.file_suffixes[%d]", i)
		if suffix == "" {
			return fmt.Errorf("%s is empty", where)
		}
		if strings.ContainsAny(suffix, "./\\ ") {
			return fmt.Errorf("%s %q must be a bare suffix (no dot, slash or space)", where, suffix)
		}
		if suffix != strings.ToLower(suffix) {
			return fmt.Errorf("%s %q must be lowercase — a suffix is matched against the lowercased file extension", where, suffix)
		}
		if seen[suffix] {
			return fmt.Errorf("%s %q is declared twice", where, suffix)
		}
		seen[suffix] = true
	}
	return nil
}

// validateLocale accepts one bare language subtag.
//
// Strict deliberately: "zh-CN" and "zh-TW" are not the same language, and a core that silently
// truncated a region tag would hand a Traditional-Chinese reader a pack that decided for them. One
// tag per pack is also what makes the registry's pre-install offer — a browser language matched
// against the index — mean the same thing on both sides.
func validateLocale(locale string) error {
	if strings.TrimSpace(locale) == "" {
		return errors.New("capabilities.i18n.locale is required — a bare language subtag such as \"zh\", \"fr\" or \"ko\"")
	}
	if langSubtag.MatchString(locale) {
		return nil
	}
	// Only claim the lowercase rule when that is the whole mistake. "zh-CN" has an uppercase letter
	// and a region, and its author needs to hear about the region: telling them to lowercase it would
	// send them off with a tag that is still refused.
	if langSubtag.MatchString(strings.ToLower(locale)) {
		return fmt.Errorf("capabilities.i18n.locale %q must be lowercase — a language tag is matched as written", locale)
	}
	return fmt.Errorf("capabilities.i18n.locale %q is not a bare BCP-47 language subtag — 2-3 or 5-8 lowercase letters, with no region, script or modifier after it: use \"zh\", not \"zh-CN\" or \"fr_FR@euro\"", locale)
}

// maxPackAssetPathLen bounds a declared asset path. Catalog names, prompt directories and
// stylesheets are short by nature; the bound exists so a manifest cannot smuggle a megabyte of
// path into a log line or an error message.
const maxPackAssetPathLen = 200

// validateAssetRelPath is the containment rule for every path a manifest declares inside its own
// directory: the i18n catalog, the prompt overlay, a stylesheet. The browser turns each one into a
// request against this server, so a path that escapes the directory with `..` would be an
// authenticated read of anything the app serves.
func validateAssetRelPath(where, value string, required bool) error {
	if value == "" {
		if required {
			return fmt.Errorf("%s is required — the extension's own file, relative to its own directory", where)
		}
		return nil
	}
	if len(value) > maxPackAssetPathLen {
		return fmt.Errorf("%s is longer than %d characters", where, maxPackAssetPathLen)
	}
	if strings.ContainsAny(value, "\x00\n\r\t") || strings.IndexFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return fmt.Errorf("%s %q contains a control character", where, value)
	}
	if externalRef.MatchString(value) || strings.HasPrefix(value, "//") {
		return fmt.Errorf("%s %q is an external reference — an extension ships its files inside its own directory, and a resource loaded from a host nobody chose is not that file", where, value)
	}
	if filepath.IsAbs(value) || filepath.VolumeName(value) != "" || strings.HasPrefix(value, "/") {
		return fmt.Errorf("%s %q is absolute — the path is resolved inside the extension's own directory", where, value)
	}
	if strings.Contains(value, "\\") {
		return fmt.Errorf("%s %q must use '/' separators", where, value)
	}
	for _, seg := range strings.Split(value, "/") {
		switch seg {
		case "":
			return fmt.Errorf("%s %q has an empty path segment", where, value)
		case ".", "..":
			return fmt.Errorf("%s %q must not contain '.' or '..' — it is a plain path inside the extension's own directory", where, value)
		}
	}
	return nil
}

// packFilePath resolves a pack-relative path inside the pack's directory and proves the result is
// still inside it. The lexical check above is the readable error; this is the enforcement, because
// filepath.Join collapses what a check like the one above refused to see.
func packFilePath(packDir, rel string) (string, bool) {
	rel = strings.TrimSpace(rel)
	if rel == "" || filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return "", false
	}
	full := filepath.Clean(filepath.Join(packDir, rel))
	inside, err := filepath.Rel(filepath.Clean(packDir), full)
	if err != nil || !fsutil.RelBelowRoot(inside) {
		return "", false
	}
	return full, true
}

// validateI18N refuses a manifest whose i18n block cannot be used as declared. Pass extDir "" when
// nothing was fetched.
func validateI18N(caps *Capabilities, extDir string) error {
	c := caps.GetI18N()
	if c == nil {
		return nil
	}
	if others := caps.otherCapabilityNames(); len(others) > 0 {
		return fmt.Errorf("capabilities.i18n: a translation pack declares i18n and nothing else, but this manifest also declares %s. A pack gets no sandbox, no mounts, no network and no permissions — install the pack and the other extension separately",
			strings.Join(others, ", "))
	}
	if err := c.Validate(); err != nil {
		return err
	}
	if extDir == "" {
		return nil
	}
	if st, err := os.Stat(extDir); err != nil || !st.IsDir() {
		// The pack is not on disk, so there is nothing to read and nothing to refuse.
		return nil
	}
	return validateI18NFiles(c, extDir)
}

// otherCapabilityNames lists every capability key declared beside i18n, in the order Capabilities
// declares them. The names are what the refusal quotes: an author has to be told which field to delete.
func (c *Capabilities) otherCapabilityNames() []string {
	if c == nil {
		return nil
	}
	var others []string
	if c.LSP != nil {
		others = append(others, "lsp")
	}
	if c.UI != nil {
		others = append(others, "ui")
	}
	if c.CSS != nil {
		others = append(others, "css")
	}
	if c.Agent != nil {
		others = append(others, "agent")
	}
	if c.Network != nil {
		others = append(others, "network")
	}
	if c.LLM != nil {
		others = append(others, "llm")
	}
	if len(c.Tools) > 0 {
		others = append(others, "tools")
	}
	return others
}

// pluralCategories are the forms `Intl.PluralRules` can answer with. A counted message may ship as
// one of these instead of a string — {"card.tasks": {"one": "…", "other": "…"}} — because "1 task /
// 3 tasks" is not one string, and each language decides its own forms: some answer one/other, some
// one/few/many/other, and some only ever `other`, which is why `other` is required and sufficient.
// The frontend parses exactly this shape (`parseCatalog` and `I18nRuntime.render` in `$lib/i18n`),
// so refusing here what the runtime would render, or accepting what it would drop, is the same bug
// in opposite directions.
var pluralCategories = map[string]bool{
	"zero": true, "one": true, "two": true, "few": true, "many": true, "other": true,
}

// validateCatalogValue accepts a translated string or a plural table of them, refusing everything
// else with the offending value quoted into the message — the installer shows this string, and
// "app.title is null" is the diagnosis.
func validateCatalogValue(messagesURL, key string, value jsontext.Value) error {
	notAString := fmt.Errorf("capabilities.i18n.messages_url %q: %s is %s, not a translated string — every value is a string or a plural table of them, and a null renders as a blank where a label belongs", messagesURL, key, value)
	if len(value) == 0 {
		return notAString
	}
	// Decoded as `any` rather than into a string: a JSON null must be refused (it is the loader being handed
	// nothing where a label belongs), and a nested object is a plural table only if its keys say so.
	var decoded any
	if err := json.Unmarshal(value, &decoded); err != nil {
		return notAString
	}
	if _, isString := decoded.(string); isString {
		return nil
	}
	forms, isObject := decoded.(map[string]any)
	if !isObject {
		return notAString
	}
	return validatePluralForms(messagesURL, key, forms)
}

// validatePluralForms refuses a table from which no form could be selected: an unknown category is
// a typo that would never be read, a non-string form is the null problem again, and a table without
// `other` has no answer for the counts its own language has no name for.
func validatePluralForms(messagesURL, key string, forms map[string]any) error {
	names := slices.Sorted(maps.Keys(forms))
	for _, name := range names {
		if !pluralCategories[name] {
			return fmt.Errorf("capabilities.i18n.messages_url %q: %s is not a translated string — %q is not a plural category Intl can answer with (zero, one, two, few, many, other)", messagesURL, key, name)
		}
		if _, isText := forms[name].(string); !isText {
			return fmt.Errorf("capabilities.i18n.messages_url %q: %s is not a translated string — the %q plural form is not a string", messagesURL, key, name)
		}
	}
	if _, ok := forms["other"]; !ok {
		return fmt.Errorf("capabilities.i18n.messages_url %q: %s is not a translated string — a plural table needs the \"other\" form, the only category every language has", messagesURL, key)
	}
	return nil
}

// validateI18NFiles reads the declared assets. A catalog that will not parse is not discovered when
// the interface first paints in another language, and a template that will not compile is not
// discovered mid-turn: both are refused here, once, at install.
func validateI18NFiles(c *I18NConfig, packDir string) error {
	msgPath, ok := packFilePath(packDir, c.MessagesURL)
	if !ok {
		return fmt.Errorf("capabilities.i18n.messages_url %q does not resolve inside the pack's own directory", c.MessagesURL)
	}
	data, err := os.ReadFile(msgPath)
	if err != nil {
		return fmt.Errorf("capabilities.i18n.messages_url %q cannot be read: %w", c.MessagesURL, err)
	}
	var catalog map[string]jsontext.Value
	if err := json.Unmarshal(data, &catalog); err != nil {
		return fmt.Errorf("capabilities.i18n.messages_url %q is not a message catalog — a JSON object of message key to translated string: %w", c.MessagesURL, err)
	}
	// Decoded as raw values rather than straight into map[string]string, which would take a JSON null
	// as the empty string. A null is not a translation: it is the loader being handed nothing where a
	// label belongs, and a mistake a translator makes with a find-and-replace.
	keys := slices.Sorted(maps.Keys(catalog))
	for _, key := range keys {
		if err := validateCatalogValue(c.MessagesURL, key, catalog[key]); err != nil {
			return err
		}
	}
	if c.PromptsDir == "" {
		return nil
	}

	dir, ok := packFilePath(packDir, c.PromptsDir)
	if !ok {
		return fmt.Errorf("capabilities.i18n.prompts_dir %q does not resolve inside the pack's own directory", c.PromptsDir)
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return fmt.Errorf("capabilities.i18n.prompts_dir %q is not a directory the pack ships", c.PromptsDir)
	}
	count := 0
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.EqualFold(filepath.Ext(d.Name()), templateExt) {
			return nil
		}
		count++
		// Named relative to the pack, not by the absolute path: this string reaches the browser as the
		// install failure, and it has to say which of the pack's own files broke.
		name, relErr := filepath.Rel(packDir, path)
		if relErr != nil {
			name = filepath.Base(path)
		}
		// Parsed with the renderer's own function names: an unregistered function is a parse error, so a
		// check that parsed without them would refuse a template the loader accepts.
		if _, parseErr := template.New(filepath.Base(path)).Funcs(prompts.FuncMap()).ParseFiles(path); parseErr != nil {
			return fmt.Errorf("%s does not parse as a prompt template: %w", name, parseErr)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("capabilities.i18n.prompts_dir: %w", err)
	}
	// A directory that overrides nothing is the dependency-cache failure again: the declaration reads
	// as a translated prompt set, and every turn silently renders the English original.
	if count == 0 {
		return fmt.Errorf("capabilities.i18n.prompts_dir %q contains no %s file — drop the declaration or ship the templates it promises", c.PromptsDir, templateExt)
	}
	return nil
}

// templateExt is the one file extension a prompt overlay is made of.
const templateExt = ".tmpl"

func validatePair(where string, p CommentToken) error {
	if p.Open == "" || p.Close == "" {
		return fmt.Errorf("%s needs both open and close (got open=%q close=%q)", where, p.Open, p.Close)
	}
	if p.Open == p.Close {
		return fmt.Errorf("%s open and close are identical (%q) — nothing can tell them apart", where, p.Open)
	}
	return nil
}
