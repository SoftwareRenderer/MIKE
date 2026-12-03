package lsp

// LSPProcess names one language server process; in production a gVisor sandbox run by
// ExtensionLSPManager. Workspace and Language drive LSPHandler routing and disconnect cleanup.
type LSPProcess struct {
	Workspace string
	Language  string
}

func processKey(workspacePath, language string) string {
	return workspacePath + "\t" + language
}
