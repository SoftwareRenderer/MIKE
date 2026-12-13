package exec

import (
	"context"
	"encoding/json/jsontext"

	"mike/backend/lsp"
)

// lspManager is the part of *lsp.ExtensionLSPManager that TaskExecutor uses. The concrete type satisfies
// it; tests inject fakes.
type lspManager interface {
	GetRegistry() *lsp.ExtensionRegistry
	GetOrCreate(ctx context.Context, workspacePath, language string) (*lsp.LSPProcess, error)
	Release(workspacePath, language string)
	EnsureInitialized(ctx context.Context, workspacePath string, cfg *lsp.ServerConfig) error
	SyncDocument(ctx context.Context, workspacePath, filePath string, cfg *lsp.ServerConfig) (string, bool, error)
	Subscribe() chan lsp.ServerMessage
	Unsubscribe(ch chan lsp.ServerMessage)
	IsToolCallsEnabledForFile(filePath string) bool
	LSPRequest(ctx context.Context, workspacePath, filePath, method string, params any) (jsontext.Value, error)
	// FilesChanged ends the language-server connections of this workspace whose
	// extension declared one of the changed files as a reason to re-read the
	// project (`reload_files`). Returns true if any connection was ended.
	FilesChanged(workspacePath string, changed []string) bool
}
