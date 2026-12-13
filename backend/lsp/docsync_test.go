package lsp

import (
	"encoding/binary"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"mike/backend/extensions"
	"mike/backend/fsutil"

	"mike/pkg/bridge"
	"mike/pkg/bridge/protocol"
)

func TestDecideDocSync(t *testing.T) {
	tests := []struct {
		name        string
		opened      bool
		lastSent    string
		onDisk      string
		lastVersion int
		want        docSyncAction
	}{
		{
			name:   "never opened -> didOpen version 1",
			opened: false,
			onDisk: "a",
			want:   docSyncAction{kind: "open", version: 1},
		},
		{
			name:        "opened, unchanged -> no sync",
			opened:      true,
			lastSent:    "a",
			onDisk:      "a",
			lastVersion: 1,
			want:        docSyncAction{},
		},
		{
			name:        "opened, content changed -> didChange with bumped version",
			opened:      true,
			lastSent:    "a",
			onDisk:      "b",
			lastVersion: 1,
			want:        docSyncAction{kind: "change", version: 2},
		},
		{
			name:        "multiple changes keep bumping version",
			opened:      true,
			lastSent:    "b",
			onDisk:      "c",
			lastVersion: 3,
			want:        docSyncAction{kind: "change", version: 4},
		},
		{
			name:        "empty content counts as a change",
			opened:      true,
			lastSent:    "a",
			onDisk:      "",
			lastVersion: 1,
			want:        docSyncAction{kind: "change", version: 2},
		},
		{
			name:        "never opened wins even when content matches a stale record",
			opened:      false,
			lastSent:    "a",
			onDisk:      "a",
			lastVersion: 7,
			want:        docSyncAction{kind: "open", version: 1},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := decideDocSync(tt.opened, tt.lastSent, tt.onDisk, tt.lastVersion)
			if got != tt.want {
				t.Errorf("decideDocSync(%v, %q, %q, %d) = %+v, want %+v", tt.opened, tt.lastSent, tt.onDisk, tt.lastVersion, got, tt.want)
			}
		})
	}
}

// The wire languageId is the extension's declaration, not the routing language: tsserver needs the
// ts/tsx/js/jsx difference and keeps the first didOpen's verdict for the URI's whole life.
func TestServerConfigLanguageIDFor(t *testing.T) {
	ts := &ServerConfig{
		Language: "typescript",
		FileTypes: []extensions.LSPFileType{
			{Extension: "ts", LanguageID: "typescript"},
			{Extension: "tsx", LanguageID: "typescriptreact"},
			{Extension: "js", LanguageID: "javascript"},
			{Extension: "jsx", LanguageID: "javascriptreact"},
		},
	}
	goCfg := &ServerConfig{Language: "go", FileTypes: []extensions.LSPFileType{{Extension: "go", LanguageID: "go"}}}

	tests := []struct {
		name string
		cfg  *ServerConfig
		path string
		want string
	}{
		{"tsx is typescriptreact, not the routing language", ts, "src/App.tsx", "typescriptreact"},
		{"jsx is javascriptreact", ts, "src/App.jsx", "javascriptreact"},
		{"plain ts", ts, "src/lib/util.ts", "typescript"},
		{"js is javascript, so tsserver stops type-checking it", ts, "legacy/app.js", "javascript"},
		{"upper-case path", ts, "src/APP.TSX", "typescriptreact"},
		{"a suffix the manifest declares nothing for falls back to the language", ts, "notes.txt", "typescript"},
		{"other extensions are untouched", goCfg, "main.go", "go"},
		{"nil config answers nothing", nil, "main.go", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.LanguageIDFor(tt.path); got != tt.want {
				t.Errorf("LanguageIDFor(%q) = %q, want %q", tt.path, got, tt.want)
			}
		})
	}
}

// The document sync's read is the server's own, so a path walking out of the workspace is stopped
// here or it happens.
func TestDocSyncPathStaysInsideTheWorkspace(t *testing.T) {
	home := t.TempDir()
	workspace := filepath.Join(home, "worktrees")
	// The worktree layout a tool's relative path is joined onto: <workspace>/<project>/<task>.
	worktree := filepath.Join(workspace, "frost", "amber")
	if err := os.MkdirAll(filepath.Join(worktree, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	sibling := filepath.Join(home, "secrets")
	if err := os.MkdirAll(sibling, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(sibling, "id_rsa")
	if err := os.WriteFile(secret, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := docSyncPath(workspace, "frost/amber/src/main.go")
	if err != nil {
		t.Fatalf("a file inside the workspace was refused: %v", err)
	}
	if got != filepath.Join(worktree, "src", "main.go") {
		t.Errorf("docSyncPath = %q, want the joined workspace path", got)
	}

	for _, escape := range []string{
		"../../secrets/id_rsa",
		"frost/amber/../../../secrets/id_rsa",
	} {
		if got, err := docSyncPath(workspace, escape); err == nil {
			t.Errorf("docSyncPath(%q) = %q, want a refusal", escape, got)
		} else if !errors.Is(err, fsutil.ErrOutside) {
			t.Errorf("docSyncPath(%q) failed with %v, want ErrOutside", escape, err)
		}
	}

	// An absolute path is not an escape: filepath.Join drops what precedes it.
	if got, err := docSyncPath(workspace, "/etc/passwd"); err != nil || got != filepath.Join(workspace, "etc", "passwd") {
		t.Errorf(`docSyncPath("/etc/passwd") = %q, %v; want it resolved inside the workspace`, got, err)
	}

	// A link in the worktree escapes only after the join, so the lexical check would pass it.
	link := filepath.Join(worktree, "src", "link.go")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if got, err := docSyncPath(workspace, "frost/amber/src/link.go"); err == nil {
		t.Errorf("a symlink out of the workspace was read anyway: %q", got)
	}
}

// TestReadDocForSyncRefusesANameThatIsNotAFile: the text a document sync sends lands in a language server
// inside the task's own container, so a name that stopped being a regular file is refused — and a FIFO,
// whose open waits for a writer, must not be opened at all.
func TestReadDocForSyncRefusesANameThatIsNotAFile(t *testing.T) {
	home := t.TempDir()
	workspace := filepath.Join(home, "worktrees")
	worktree := filepath.Join(workspace, "frost", "amber")
	if err := os.MkdirAll(filepath.Join(worktree, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "src", "main.go"), []byte("package main"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readDocForSync(workspace, "frost/amber/src/main.go", 1<<20)
	if err != nil {
		t.Fatalf("an ordinary file was refused: %v", err)
	}
	if got != "package main" {
		t.Errorf("read %q, want the file's text", got)
	}

	if err := syscall.Mkfifo(filepath.Join(worktree, "src", "pipe.go"), 0o644); err != nil {
		t.Fatalf("plant the irregular name this read must refuse: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := readDocForSync(workspace, "frost/amber/src/pipe.go", 1<<20)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a FIFO was read as a document's text")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("readDocForSync never answered: it opened the name, and the name is a FIFO")
	}
}

// TestADocumentOverTheCeilingIsRefusedRatherThanReadWhole: the text a document sync sends is handed to a
// language server inside a container, and today it is read with no ceiling at all. One generated file is
// then however large the file is, and the sync's caller cannot tell it was the read that cost.
func TestADocumentOverTheCeilingIsRefusedRatherThanReadWhole(t *testing.T) {
	dir := t.TempDir()
	body := strings.Repeat("x", 4096)
	if err := os.WriteFile(filepath.Join(dir, "generated.go"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := readDocForSync(dir, "generated.go", 1024)
	if err == nil {
		t.Fatal("a document over the ceiling was read as a language server's text")
	}
	if !strings.Contains(err.Error(), "1024") {
		t.Errorf("the refusal %q does not name the ceiling it refused against", err)
	}

	got, err := readDocForSync(dir, "generated.go", 1<<20)
	if err != nil {
		t.Fatalf("the same file under the ceiling was refused: %v", err)
	}
	if got != body {
		t.Errorf("read %d bytes, want the file's whole %d", len(got), len(body))
	}
}

// countingReader says out loud whether a body was read at all.
type countingReader struct{ reads int }

func (r *countingReader) Read([]byte) (int, error) {
	r.reads++
	return 0, errors.New("the body was read")
}

// TestTheSizedReadRefusesByTheSizeItWasGivenBeforeReading: the ceiling is worth nothing if the bytes have
// to be read to find out they crossed it. `size` is the stat OpenChecked already answered with.
func TestTheSizedReadRefusesByTheSizeItWasGivenBeforeReading(t *testing.T) {
	body := &countingReader{}

	_, err := readCapped(body, 2048, 1024, "generated.go")
	if err == nil {
		t.Fatal("a body whose own size is over the ceiling was accepted")
	}
	if body.reads != 0 {
		t.Errorf("the body was read %d times after its size already said it was too large", body.reads)
	}
	if !strings.Contains(err.Error(), "generated.go") {
		t.Errorf("the refusal %q does not name the document it refused", err)
	}
}

// TestTheSizedReadNeverReturnsATruncatedDocument: a file that grew since its size was taken is refused
// whole, not handed back cut at the ceiling — a document the server believes is complete is the answer
// every later request is computed from.
func TestTheSizedReadNeverReturnsATruncatedDocument(t *testing.T) {
	t.Run("grew within the ceiling", func(t *testing.T) {
		got, err := readCapped(strings.NewReader("hello"), 3, 8, "grew.go")
		if err != nil {
			t.Fatalf("a document that grew inside the ceiling was refused: %v", err)
		}
		if string(got) != "hello" {
			t.Errorf("read %q, want the whole body", got)
		}
	})

	t.Run("grew past the ceiling", func(t *testing.T) {
		if _, err := readCapped(strings.NewReader("hello"), 3, 4, "grew.go"); err == nil {
			t.Error("a body read past the ceiling was accepted")
		}
	})

	t.Run("a size nothing measured", func(t *testing.T) {
		if _, err := readCapped(strings.NewReader("hello"), -1, 8, "unsized.go"); err == nil {
			t.Error("a body with no size in front of it was read")
		}
	})
}

// recordingBridge is the stand-in bridge of bridgePair that keeps what it was told rather than counting:
// a test that has to tell a didOpen from a didChange reads the method back out of the frames.
func recordingBridge(t *testing.T) (*bridge.Client, func() []string) {
	t.Helper()
	bridgeRead, hostWrite := io.Pipe() // the client writes, the stand-in bridge reads
	hostRead, bridgeWrite := io.Pipe() // the stand-in bridge writes, the client reads

	cl := bridge.NewClient(hostWrite, hostRead)
	var (
		mu      sync.Mutex
		methods []string
	)
	go func() {
		for {
			frame, err := protocol.ReadFrame(bridgeRead)
			if err != nil {
				return
			}
			if frame.Type != protocol.TypeNotification || len(frame.Payload) < 6 || frame.Payload[0] != protocol.MethodLSP {
				continue
			}
			// LSPWrite wraps the JSON-RPC frame in the bridge's own envelope: method byte, reserved
			// byte, length, then the params.
			body := frame.Payload[6:]
			if n := binary.BigEndian.Uint32(frame.Payload[2:6]); n < uint32(len(body)) {
				body = body[:n]
			}
			var params protocol.LSPParams
			var msg struct {
				Method string `json:"method"`
			}
			if json.Unmarshal(body, &params) != nil || json.Unmarshal(params.Raw, &msg) != nil {
				continue
			}
			mu.Lock()
			methods = append(methods, msg.Method)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = cl.Close()
		_ = hostWrite.Close()
		_ = bridgeWrite.Close()
	})
	return cl, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(methods)
	}
}

// waitForMethods waits for the stand-in bridge to have been told exactly this sequence, because the write
// that queued a notification returns before the frame has been read.
func waitForMethods(t *testing.T, methods func() []string, want []string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if slices.Equal(methods(), want) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the server was told %v, want %v", methods(), want)
}

// TestAnEvictedDocumentIsOpenedAgainRatherThanLeftStale: what a connection remembers of every document an
// editor ever opened is memory that outlives them all, so the cache is bounded. The bound is only safe
// because an unknown URI is "never opened" to decideDocSync — an evicted document goes back as a didOpen,
// and the server is never left answering from text this connection stopped remembering.
func TestAnEvictedDocumentIsOpenedAgainRatherThanLeftStale(t *testing.T) {
	dir := t.TempDir()
	// Nine documents of exactly the single-document budget: 9 MiB remembered against 8 MiB allowed, so
	// the first one is the eviction and the last is still held.
	const docs = 9
	names := make([]string, docs)
	big := strings.Repeat("a", int(maxSyncedDocBytes))
	for i := range docs {
		names[i] = fmt.Sprintf("f%02d.go", i)
		if err := os.WriteFile(filepath.Join(dir, names[i]), []byte(big), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	cl, methods := recordingBridge(t)
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}, serverCh: make(chan jsontext.Value, 8)}
	m.clients[processKey(dir, "go")] = newSandboxClient(cl, dir, "go", "gopls", nil)
	ctx := t.Context()

	opened := make([]string, 0, docs)
	for _, name := range names {
		synced, err := m.ensureDocSync(ctx, m.clients[processKey(dir, "go")], "file://"+filepath.Join(dir, name), dir, name, goCfg())
		if err != nil {
			t.Fatalf("ensureDocSync(%s): %v", name, err)
		}
		if !synced {
			t.Fatalf("ensureDocSync(%s) sent nothing; the server has never seen this file", name)
		}
		opened = append(opened, "textDocument/didOpen")
		waitForMethods(t, methods, opened)
	}

	// A document the cache still holds and whose text has not moved is asked about and answered with
	// nothing: the cache is consulted, not bypassed.
	synced, err := m.ensureDocSync(ctx, m.clients[processKey(dir, "go")], "file://"+filepath.Join(dir, names[docs-1]), dir, names[docs-1], goCfg())
	if err != nil {
		t.Fatalf("re-sync of a held document: %v", err)
	}
	if synced {
		t.Error("a document the cache holds was sent again; the server will not report text it already has")
	}

	// The evicted one must go back as a fresh didOpen. Reporting "already in sync" here is the stale
	// answer: the server was told nothing about it since the entry went.
	synced, err = m.ensureDocSync(ctx, m.clients[processKey(dir, "go")], "file://"+filepath.Join(dir, names[0]), dir, names[0], goCfg())
	if err != nil {
		t.Fatalf("re-sync of the evicted document: %v", err)
	}
	if !synced {
		t.Error("the evicted document was reported already in sync; the server holds no copy of it")
	}
	waitForMethods(t, methods, append(opened, "textDocument/didOpen"))
}

// TestADocumentTooLargeToRememberIsStillSynced: a document over the single-document budget is sent, and
// simply not remembered, so one vendored file cannot push every document an editor opened out of the
// cache.
func TestADocumentTooLargeToRememberIsStillSynced(t *testing.T) {
	dir := t.TempDir()
	huge := strings.Repeat("b", int(maxSyncedDocBytes)+1)
	if err := os.WriteFile(filepath.Join(dir, "vendor.go"), []byte(huge), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main"), 0o600); err != nil {
		t.Fatal(err)
	}

	cl, methods := recordingBridge(t)
	m := &ExtensionLSPManager{clients: map[string]*sandboxClient{}, serverCh: make(chan jsontext.Value, 8)}
	sc := newSandboxClient(cl, dir, "go", "gopls", nil)
	m.clients[processKey(dir, "go")] = sc
	ctx := t.Context()
	uri := func(name string) string { return "file://" + filepath.Join(dir, name) }

	if _, err := m.ensureDocSync(ctx, sc, uri("vendor.go"), dir, "vendor.go", goCfg()); err != nil {
		t.Fatalf("the over-budget document was refused: %v", err)
	}
	if _, _, opened := sc.docs.synced(uri("vendor.go")); opened {
		t.Error("a document over the single-document budget was remembered")
	}
	if _, err := m.ensureDocSync(ctx, sc, uri("main.go"), dir, "main.go", goCfg()); err != nil {
		t.Fatalf("sync of the ordinary document: %v", err)
	}
	if _, _, opened := sc.docs.synced(uri("main.go")); !opened {
		t.Error("the ordinary document was evicted by one oversized file")
	}
	waitForMethods(t, methods, []string{"textDocument/didOpen", "textDocument/didOpen"})
}
