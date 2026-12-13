package lsp

// LSPProcess names one language server process; in production a gVisor sandbox run by
// ExtensionLSPManager. Workspace and Language drive LSPHandler routing and disconnect cleanup.
type LSPProcess struct {
	Workspace string
	Language  string
}

// ProcessKey is one language server connection's identity: one workspace path served by one language
// server. The handler's per-session workspace set and the manager's connection store key off this same
// string, which is what makes a frame stamped at its source matchable to the sessions holding it.
func ProcessKey(workspacePath, language string) string {
	return workspacePath + "\t" + language
}
