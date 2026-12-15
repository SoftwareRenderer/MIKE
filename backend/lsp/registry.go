package lsp

import (
	"mike/backend/extensions"
)

// Which language server owns a file, answered from the installed extensions.

// ServerConfig holds the configuration for a single language server. The argv is not part of it:
// the manifest is the only source of what gets executed.
type ServerConfig struct {
	Command string // binary to execute (e.g., "gopls")
	// FileTypes is what the extension declares it serves, and what its server calls each one —
	// the source of the didOpen languageId.
	FileTypes          []extensions.LSPFileType
	Language           string         // routing language, e.g., "go", "typescript"
	InitParamsOverride map[string]any // merged into initialize params sent to server
	// ChatDiagnostics is the owning extension's post-edit diagnostics gate, read once here so a
	// caller that already looked this file up needs no second read of the extension store.
	ChatDiagnostics bool
}

// LanguageIDFor returns the per-file id for document notifications, not the routing language.
// tsserver keeps the first verdict it hears for a URI.
func (c *ServerConfig) LanguageIDFor(name string) string {
	if c == nil {
		return ""
	}
	return (&extensions.LSPConfig{Language: c.Language, FileTypes: c.FileTypes}).LanguageIDFor(name)
}

// ExtensionRegistry answers language server configuration from the installed extensions. It implements the
// lspRegistry interface the LSP handler uses.
type ExtensionRegistry struct {
	extStore *extensions.ExtensionStore
}

// NewExtensionRegistry returns a registry reading that extension store.
func NewExtensionRegistry(extStore *extensions.ExtensionStore) *ExtensionRegistry {
	return &ExtensionRegistry{extStore: extStore}
}

// Lookup returns the ServerConfig for a file path or a workspace, judged by the extension's own declared
// file pattern.
func (r *ExtensionRegistry) Lookup(fileOrPath string) *ServerConfig {
	ext, err := firstEnabledLSP(r.extStore, func(_ *extensions.Extension, lspCfg *extensions.LSPConfig) bool {
		// A workspace path with no suffix still resolves when its directory name names the language;
		// extensions.LSPConfig.fileTypeFor owns that rule and MatchesFile answers it.
		return lspCfg.MatchesFile(fileOrPath)
	})
	if err != nil || ext == nil {
		return nil
	}
	return r.toServerConfig(ext)
}

// HasAnyLSPToolCallsExtension reports whether any enabled LSP extension has tool calls enabled, which
// decides whether the agent gets LSP tools at all.
func (r *ExtensionRegistry) HasAnyLSPToolCallsExtension() bool {
	ext, err := firstEnabledLSP(r.extStore, func(_ *extensions.Extension, lspCfg *extensions.LSPConfig) bool {
		return lspCfg.IsToolCallsEnabled()
	})
	return err == nil && ext != nil
}

func (r *ExtensionRegistry) toServerConfig(ext *extensions.Extension) *ServerConfig {
	lspCfg := ext.Manifest.Capabilities.GetLSP()
	if lspCfg == nil {
		return nil
	}

	return &ServerConfig{
		Language:           lspCfg.Language,
		Command:            lspCfg.Command,
		FileTypes:          lspCfg.FileTypes,
		InitParamsOverride: lspCfg.InitParamsOverride,
		ChatDiagnostics:    lspCfg.IsChatDiagnosticsEnabled(),
	}
}
