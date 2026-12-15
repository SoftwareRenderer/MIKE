package lsp

import (
	"container/list"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"path/filepath"
	"sync"

	"mike/backend/fsutil"
	"mike/backend/startup"
)

// Keeping the server's copy of a document in line with the file on disk. A server over a
// bind mount gets no file-watch events, so the turn's own read is what notices a change.

// docSyncAction says what ensureDocSync must send to keep the server's document copy in sync with the
// on-disk file.
type docSyncAction struct {
	kind    string // "" (no sync), "open" (didOpen), or "change" (didChange)
	version int    // LSP document version to send (for open/change)
}

// decideDocSync is the pure sync decision: didOpen when the server has never seen the file, didChange when
// the on-disk content diverged, nothing otherwise.
func decideDocSync(opened bool, lastSent, onDisk string, lastVersion int) docSyncAction {
	if !opened {
		return docSyncAction{kind: "open", version: 1}
	}
	if lastSent != onDisk {
		return docSyncAction{kind: "change", version: lastVersion + 1}
	}
	return docSyncAction{}
}

// docSyncPath resolves the file a document sync is about to read against its workspace. filePath is a tool
// argument joined to the workspace, and the read is the server's own: hostGuard refuses the sandboxed
// task's, which leaves this one.
func docSyncPath(workspacePath, filePath string) (string, error) {
	return fsutil.Contained(filepath.Join(workspacePath, filePath), []string{workspacePath})
}

// readDocForSync reads the file docSyncPath() jailed, opened as the file that jail looked at. The reader
// is a language server inside the task's own container, so the bytes cross to whoever can plant the name.
func readDocForSync(workspacePath, filePath string, limit int64) (string, error) {
	absPath, err := docSyncPath(workspacePath, filePath)
	if err != nil {
		return "", err
	}
	f, info, err := fsutil.OpenChecked(absPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	content, err := readCapped(f, info.Size(), limit, filePath)
	if err != nil {
		return "", err
	}
	return string(content), nil
}

// readCapped reads one document for a sync and never hands back a body over the ceiling. fsutil.ReadSized
// reads it: the size the stat promised is checked before a byte is read, and the bytes that arrived are
// checked after.
func readCapped(r io.Reader, size, limit int64, name string) ([]byte, error) {
	if size < 0 || size > limit {
		return nil, fmt.Errorf("%s is %d bytes, over the %d byte limit for one document sync", name, size, limit)
	}
	body, err := fsutil.ReadSized(r, size, limit)
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%s grew past the %d byte limit for one document sync", name, limit)
	}
	return body, nil
}

// The cache is bounded in bytes rather than in documents: one entry costs a whole file body, and the
// connection outlives every document an editor opened in it.
const (
	maxSyncedDocBytes  int64 = 1 << 20
	maxSyncedDocsBytes int64 = 8 << 20
)

// docEntry is one document the connection last synced.
type docEntry struct {
	uri     string
	content string
	version int
}

// docCache is the text a connection last sent per URI, least recently synced at the front. A language
// server watches nothing, so this is how an on-disk change becomes a didChange. It is an optimisation and
// never a premise: decideDocSync reads an unknown URI as "never opened", so an evicted document is
// re-`didOpen`ed rather than answered from stale text.
type docCache struct {
	mu    sync.Mutex
	nodes map[string]*list.Element // URI → its node in order
	order *list.List               // *docEntry, front = least recently synced
	bytes int64
}

// synced answers what this connection last sent for a URI and whether it ever opened it, and marks the
// document most recently synced.
func (d *docCache) synced(uri string) (content string, version int, opened bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	elem, ok := d.nodes[uri]
	if !ok {
		return "", 0, false
	}
	d.order.MoveToBack(elem)
	entry := elem.Value.(*docEntry)
	return entry.content, entry.version, true
}

// remember records what was just sent for a URI, then evicts the least recently synced until the whole
// cache fits. A document over the single-document budget is not remembered at all: one file may not hold
// the cache hostage, and re-reading it costs the caller one stat.
func (d *docCache) remember(uri, content string, version int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.nodes == nil {
		d.nodes = make(map[string]*list.Element)
		d.order = list.New()
	}
	d.dropLocked(uri)
	if int64(len(content)) > maxSyncedDocBytes {
		return
	}
	d.nodes[uri] = d.order.PushBack(&docEntry{uri: uri, content: content, version: version})
	d.bytes += int64(len(content))
	for d.bytes > maxSyncedDocsBytes {
		oldest := d.order.Front()
		if oldest == nil {
			return
		}
		d.dropLocked(oldest.Value.(*docEntry).uri)
	}
}

// dropLocked removes one URI from the cache. The caller holds d.mu.
func (d *docCache) dropLocked(uri string) {
	elem, ok := d.nodes[uri]
	if !ok {
		return
	}
	d.bytes -= int64(len(elem.Value.(*docEntry).content))
	delete(d.nodes, uri)
	d.order.Remove(elem)
}

// ensureDocSync sends didOpen or didChange so the server never works from stale content, and reports
// whether it sent anything: a server that already holds this exact text will not republish it, so a caller
// waiting for a notification needs to know none is coming.
func (m *ExtensionLSPManager) ensureDocSync(ctx context.Context, sc *sandboxClient, uri, workspacePath, filePath string, cfg *ServerConfig) (bool, error) {
	content, err := readDocForSync(workspacePath, filePath, m.docSyncLimit())
	if err != nil {
		return false, fmt.Errorf("read file for doc sync: %w", err)
	}

	lastSent, lastVersion, opened := sc.docs.synced(uri)
	action := decideDocSync(opened, lastSent, content, lastVersion)
	switch action.kind {
	case "open":
		// The extension's per-file languageId, never the routing language.
		if err := m.lspDidOpen(ctx, sc, uri, cfg.LanguageIDFor(filePath), content, action.version); err != nil {
			return false, err
		}
	case "change":
		if err := m.lspDidChange(ctx, sc, uri, content, action.version); err != nil {
			return false, err
		}
	default:
		return false, nil
	}
	sc.docs.remember(uri, content, action.version)
	return true, nil
}

// docSyncLimit is the ceiling one document sync reads. Zero is "not given", not "unlimited": a manager
// built without the constructor (a test) gets the default ceiling, never an unlimited read.
func (m *ExtensionLSPManager) docSyncLimit() int64 {
	if m.docSyncBytes > 0 {
		return m.docSyncBytes
	}
	return startup.DefaultFileSizeLimitBytes
}

// lspDidOpen sends a textDocument/didOpen notification. The declared languageId matters for tsserver,
// which turns it into a ScriptKind whose first answer sticks; other servers take the language from the
// file name.
func (m *ExtensionLSPManager) lspDidOpen(ctx context.Context, sc *sandboxClient, uri, language, content string, version int) error {
	notify := map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didOpen",
		"params": map[string]any{
			"textDocument": map[string]any{
				"uri":        uri,
				"languageId": language,
				"version":    version,
				"text":       content,
			},
		},
	}
	return m.lspNotify(ctx, sc, notify)
}

// lspDidChange sends a textDocument/didChange notification with full-text sync (no range). It carries no
// languageId: the document's language was fixed when it was opened, which is exactly why didOpen has to
// get it right.
func (m *ExtensionLSPManager) lspDidChange(ctx context.Context, sc *sandboxClient, uri, content string, version int) error {
	notify := map[string]any{
		"jsonrpc": "2.0",
		"method":  "textDocument/didChange",
		"params": map[string]any{
			"textDocument": map[string]any{
				"uri":     uri,
				"version": version,
			},
			"contentChanges": []map[string]any{{"text": content}},
		},
	}
	return m.lspNotify(ctx, sc, notify)
}

// lspNotify marshals a JSON-RPC notification, translates its URIs to container paths, and sends it to the
// LSP server over the bridge.
func (m *ExtensionLSPManager) lspNotify(ctx context.Context, sc *sandboxClient, notify map[string]any) error {
	notifyBytes, _ := json.Marshal(notify)
	translated := translateURIsToContainer(notifyBytes, sc.workspace, sc.projectMounts)
	return sc.bridgeClient.LSPWrite(ctx, translated)
}
