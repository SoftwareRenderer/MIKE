package lsp

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"mike/backend/extensions"
	"mike/pkg/bridge"
)

// One language-server connection inside an extension sandbox, and the host↔container
// path rewriting every frame crossing that boundary needs.

// errStaleClient marks a bridge connection that outlived its process. The handler drops the workspace
// entry when it sees this, so the next request reconnects. Match it with errors.Is: matching the text
// lets a reword disable the recovery.
var errStaleClient = errors.New("stale")

// sandboxClient holds the state of one LSP connection inside a sandbox.
type sandboxClient struct {
	bridgeClient *bridge.Client
	workspace    string // host workspace path
	language     string
	extensionID  string
	// projectMounts maps host project paths to container mount paths (/mnt/<project-dirname>) for URI
	// translation.
	projectMounts map[string]string
	// initMu serializes the handshake. `initialized` and `initReply` are shared by all callers, so
	// the handshake happens once and its answer — the only one the server ever gives — outlives every
	// channel that registers on this connection.
	initMu      sync.Mutex
	initialized bool
	initReply   jsontext.Value
	// docs is what this connection last sent per document, so an on-disk change can go out as didChange.
	docs docCache
	// refs counts the holders (the editor WebSocket, a diagnostics pass). A tool call is not counted,
	// because a tool call must not pin a server forever.
	refs int
	// idle is the retirement armed when the last holder leaves, or when a connection is published with
	// none; a holder coming back stops it. Guarded by the manager's mutex, which its callback takes like
	// any other caller's.
	idle *time.Timer
	// dead is set when the server exits. The bridge connection outlives the server, so this flag stops
	// the manager from handing out a dead connection.
	dead atomic.Bool
	// extension is the record used for this connection; its manifest declares which file changes trigger
	// a project re-read. The dependency directory is not here: it is a container-level `-e` (see
	// extensions.DependencyMount), never a per-connection setting.
	extension *extensions.Extension
}

// usable reports whether requests can go through: the bridge and the server are both alive.
func (sc *sandboxClient) usable() bool {
	return sc != nil && sc.bridgeClient != nil && sc.bridgeClient.IsAlive() && !sc.dead.Load()
}

// newSandboxClient builds a sandboxClient with its caches ready. A new client has no holders.
func newSandboxClient(bridgeClient *bridge.Client, workspace, language, extensionID string, projectMounts map[string]string) *sandboxClient {
	return &sandboxClient{
		bridgeClient:  bridgeClient,
		workspace:     workspace,
		language:      language,
		extensionID:   extensionID,
		projectMounts: projectMounts,
	}
}

// swapPrefix replaces a path's leading root and reports whether it was found.
func swapPrefix(path, from, to string) (string, bool) {
	if rest, ok := strings.CutPrefix(path, from); ok {
		return to + rest, true
	}
	return "", false
}

// uriDirection names the way a frame's file URIs travel across the container boundary.
type uriDirection int

const (
	// urisToContainer rewrites host paths on a frame going to the language server.
	urisToContainer uriDirection = iota
	// urisToHost rewrites container paths on a frame coming back from it.
	urisToHost
)

// pathRoot is one pair of roots a file path may swap between.
type pathRoot struct{ from, to string }

// uriRoots lists the roots to swap for one frame, in the order they are tried. The first match
// wins, so the order is the precedence: the workspace outranks a project mount on the way into
// the container and is the last resort on the way out.
func uriRoots(workspacePath string, projectMounts map[string]string, dir uriDirection) []pathRoot {
	absWorkspace, _ := filepath.Abs(workspacePath)
	containerWorkspace := "/mnt/" + filepath.Base(absWorkspace)
	workspace := pathRoot{absWorkspace, containerWorkspace}
	if dir == urisToHost {
		workspace = pathRoot{containerWorkspace, absWorkspace}
	}
	mounts := make([]pathRoot, 0, len(projectMounts))
	for host, container := range projectMounts {
		if dir == urisToContainer {
			mounts = append(mounts, pathRoot{host, container})
		} else {
			mounts = append(mounts, pathRoot{container, host})
		}
	}
	if dir == urisToContainer {
		return append([]pathRoot{workspace}, mounts...)
	}
	return append(mounts, workspace)
}

// translateURIs rewrites every file URI in a decoded message between host and container paths.
// A URI under no declared root is left exactly as it arrived.
func translateURIs(val any, roots []pathRoot) any {
	switch v := val.(type) {
	case string:
		path, isFile := strings.CutPrefix(v, "file://")
		if !isFile {
			return v
		}
		for _, r := range roots {
			if out, ok := swapPrefix(path, r.from, r.to); ok {
				return "file://" + out
			}
		}
		return v
	case map[string]any:
		for k, child := range v {
			v[k] = translateURIs(child, roots)
		}
		return v
	case []any:
		for i, child := range v {
			v[i] = translateURIs(child, roots)
		}
		return v
	default:
		return v
	}
}

// translateURIsMsg translates the file URIs in a JSON message. It returns the message unchanged when
// the JSON is invalid, the marshal fails, or the bytes hold no `file://` — most frames hold none, and
// decoding them to rewrite nothing is not free on the router's one goroutine.
func translateURIsMsg(msg jsontext.Value, workspacePath string, projectMounts map[string]string, dir uriDirection) jsontext.Value {
	if !bytes.Contains(msg, []byte("file://")) {
		return msg
	}
	var data any
	if err := json.Unmarshal(msg, &data); err != nil {
		return msg
	}
	if b, err := json.Marshal(translateURIs(data, uriRoots(workspacePath, projectMounts, dir))); err == nil {
		return b
	}
	return msg
}

// translateURIsToContainer translates file URIs from host paths to container paths.
func translateURIsToContainer(msg jsontext.Value, workspacePath string, projectMounts map[string]string) jsontext.Value {
	return translateURIsMsg(msg, workspacePath, projectMounts, urisToContainer)
}

// translateURIsToHost translates file URIs from container paths back to host paths.
func translateURIsToHost(msg jsontext.Value, workspacePath string, projectMounts map[string]string) jsontext.Value {
	return translateURIsMsg(msg, workspacePath, projectMounts, urisToHost)
}
