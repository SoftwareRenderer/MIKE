package lsp

import (
	"io"
	"testing"

	"mike/pkg/bridge"
)

// stubBridge wires a bridge client to a stand-in bridge and hands back the two ends that stand-in
// reads from and writes to, so every fake decides only how it answers. The client and both pipes
// close when the test ends.
func stubBridge(t *testing.T) (cl *bridge.Client, fromClient io.Reader, toClient io.Writer) {
	t.Helper()
	bridgeRead, hostWrite := io.Pipe() // the client writes, the stand-in bridge reads
	hostRead, bridgeWrite := io.Pipe() // the stand-in bridge writes, the client reads
	cl = bridge.NewClient(hostWrite, hostRead)
	t.Cleanup(func() {
		_ = cl.Close()
		_ = hostWrite.Close()
		_ = bridgeWrite.Close()
	})
	return cl, bridgeRead, bridgeWrite
}

// TestNewSandboxClientCachesWithoutBeingBuilt: ensureDocSync records what it sent on every tool call, so a
// client built with a struct literal dies on the first one if the document cache needs constructing first.
func TestNewSandboxClientCachesWithoutBeingBuilt(t *testing.T) {
	sc := newSandboxClient(nil, "/work/tree", "go", "ext-1", map[string]string{"/work/tree": "/mnt/tree"})

	zero := &sandboxClient{}
	zero.docs.remember("file:///work/tree/zero.go", "package main", 1)
	if _, _, opened := zero.docs.synced("file:///work/tree/zero.go"); !opened {
		t.Error("a client built with a struct literal could not record a synced document")
	}

	sc.docs.remember("file:///work/tree/main.go", "package main", 1)
	if content, version, opened := sc.docs.synced("file:///work/tree/main.go"); !opened || content != "package main" || version != 1 {
		t.Errorf("synced() = (%q, %d, %v), want the text and version that were recorded", content, version, opened)
	}
	if content, version, opened := sc.docs.synced("file:///work/tree/never.go"); opened || content != "" || version != 0 {
		t.Errorf("synced() of a URI never opened = (%q, %d, %v), want empty, 0, false — the server has not seen it", content, version, opened)
	}
	if sc.workspace != "/work/tree" || sc.language != "go" || sc.extensionID != "ext-1" {
		t.Errorf("identity fields not carried through: %+v", sc)
	}
	if mount := sc.projectMounts["/work/tree"]; mount != "/mnt/tree" {
		t.Errorf("projectMounts = %q, want %q", mount, "/mnt/tree")
	}
	if sc.initialized {
		t.Error("a fresh client must not claim to be initialized")
	}
}

// TestDocCacheEvictsAllThreeFactsAtOnce: what a URI is — opened, its text, its version — is one entry, so
// an eviction cannot leave the cache claiming a document is open while holding no text for it, which is the
// state that answers a changed file with "nothing to send".
func TestDocCacheEvictsAllThreeFactsAtOnce(t *testing.T) {
	var d docCache
	const docs = 9
	big := string(make([]byte, maxSyncedDocBytes))
	for i := range docs {
		d.remember(cacheURI(i), big, i+1)
	}
	if d.bytes > maxSyncedDocsBytes {
		t.Errorf("the cache holds %d bytes, over the %d it promises", d.bytes, maxSyncedDocsBytes)
	}
	if len(d.nodes) != docs-1 {
		t.Errorf("the cache holds %d entries, want the %d that fit", len(d.nodes), docs-1)
	}
	if _, _, opened := d.synced(cacheURI(0)); opened {
		t.Error("the least recently synced document survived the bound")
	}
	if content, version, opened := d.synced(cacheURI(docs - 1)); !opened || content != big || version != docs {
		t.Errorf("the freshest document came back as (%q, %d, %v); an eviction lost part of an entry", content, version, opened)
	}
}

// TestDocCacheReplacesWithoutDoubleCounting: re-syncing a document replaces its body, so the bytes the
// cache counts are the bodies it holds.
func TestDocCacheReplacesWithoutDoubleCounting(t *testing.T) {
	var d docCache
	d.remember("u", "1234567890", 1)
	d.remember("u", "ab", 2)
	if d.bytes != 2 {
		t.Errorf("bytes = %d, want the 2 bytes the cache now holds for the URI", d.bytes)
	}
	if len(d.nodes) != 1 {
		t.Errorf("the cache holds %d entries for one URI", len(d.nodes))
	}
	if content, version, _ := d.synced("u"); content != "ab" || version != 2 {
		t.Errorf("synced() = (%q, %d), want the text and version last sent", content, version)
	}
}

func cacheURI(i int) string { return string(rune('a'+i)) + ".go" }
