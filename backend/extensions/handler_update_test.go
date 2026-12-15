package extensions

// PUT /api/extensions/{id}: what an edit may change, what it may never widen, and the manifest
// fields a partial update leaves alone.
import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHandleUpdate(t *testing.T) {
	h := testHandler(t)
	ext := makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)
	if err := h.store.Create(ext); err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := map[string]any{
		"version": "2.0.0",
		"config": map[string]any{
			"memoryLimit": 1024,
		},
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/api/extensions/test-ext", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleUpdate(w, req, "test-ext")

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}

	var result ExtensionResponse
	if err := json.UnmarshalRead(w.Body, &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if result.Version != "2.0.0" {
		t.Errorf("Version = %q, want 2.0.0", result.Version)
	}
}

func TestHandleUpdate_ConfigMemoryLimitSync(t *testing.T) {
	h := testHandler(t)
	ext := makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)
	ext.SandboxConfig.MemoryLimit = 256 // a previously-applied limit
	if err := h.store.Create(ext); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Update with memory_limit in config (as the frontend edit form sends)
	body := map[string]any{
		"config": map[string]any{
			"memory_limit": float64(512), // JSON numbers are float64
		},
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/api/extensions/test-ext", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleUpdate(w, req, "test-ext")

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}

	got, err := h.store.ExtensionByID("test-ext")
	if err != nil {
		t.Fatalf("ExtensionByID: %v", err)
	}
	if got.SandboxConfig.MemoryLimit != 512 {
		t.Errorf("SandboxConfig.MemoryLimit = %d, want 512", got.SandboxConfig.MemoryLimit)
	}
	if ml, ok := got.Config["memory_limit"]; !ok || ml != float64(512) {
		t.Errorf("Config[\"memory_limit\"] = %v, want 512", ml)
	}
}

func TestHandleUpdate_MemoryLimitZeroClearsLimit(t *testing.T) {
	h := testHandler(t)
	ext := makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)
	ext.SandboxConfig.MemoryLimit = 512 // a previously-applied limit
	if err := h.store.Create(ext); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Save 0 (no limit) via the edit form's config payload. No sandbox is
	// running, so the live-apply path is a no-op and the update still succeeds.
	body := map[string]any{
		"config": map[string]any{
			"memory_limit": float64(0),
		},
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/api/extensions/test-ext", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleUpdate(w, req, "test-ext")

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	got, err := h.store.ExtensionByID("test-ext")
	if err != nil {
		t.Fatalf("ExtensionByID: %v", err)
	}
	if got.SandboxConfig.MemoryLimit != 0 {
		t.Errorf("SandboxConfig.MemoryLimit = %d, want 0 (cleared)", got.SandboxConfig.MemoryLimit)
	}
	if ml, ok := got.Config["memory_limit"]; !ok || ml != float64(0) {
		t.Errorf("Config[\"memory_limit\"] = %v, want 0", ml)
	}
}

func TestHandleUpdate_MemoryLimitNegativeClampedToZero(t *testing.T) {
	h := testHandler(t)
	ext := makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)
	if err := h.store.Create(ext); err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := map[string]any{
		"config": map[string]any{
			"memory_limit": float64(-64),
		},
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/api/extensions/test-ext", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleUpdate(w, req, "test-ext")

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	got, err := h.store.ExtensionByID("test-ext")
	if err != nil {
		t.Fatalf("ExtensionByID: %v", err)
	}
	if got.SandboxConfig.MemoryLimit != 0 {
		t.Errorf("SandboxConfig.MemoryLimit = %d, want 0 (negative clamped)", got.SandboxConfig.MemoryLimit)
	}
}

func TestHandleUpdate_NotFound(t *testing.T) {
	h := testHandler(t)
	body := map[string]any{
		"version": "2.0.0",
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/api/extensions/nonexistent", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleUpdate(w, req, "nonexistent")

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

func TestHandleUpdate_LSPConfig(t *testing.T) {
	h := testHandler(t)
	ext := makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)
	ext.Manifest.Capabilities = &Capabilities{LSP: &LSPConfig{
		Command: "typescript-language-server",
		Args:    []string{"--stdio"},
		FileTypes: []LSPFileType{
			{Extension: "ts", LanguageID: "typescript"},
			{Extension: "tsx", LanguageID: "typescriptreact"},
			{Extension: "js", LanguageID: "javascript"},
			{Extension: "jsx", LanguageID: "javascriptreact"},
		},
		Language: "typescript",
	}}
	if err := h.store.Create(ext); err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := map[string]any{
		"manifest": map[string]any{
			"capabilities": map[string]any{
				"lsp": map[string]any{
					"initParamsOverride": map[string]any{
						"tsserver.path": "/usr/local/lib/node_modules/typescript",
					},
				},
			},
		},
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/api/extensions/test-ext", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleUpdate(w, req, "test-ext")

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}

	updated, err := h.store.ExtensionByID("test-ext")
	if err != nil {
		t.Fatalf("ExtensionByID: %v", err)
	}
	if updated.Manifest.Capabilities.GetLSP() == nil {
		t.Fatal("LSP config is nil after update")
	}
	if updated.Manifest.Capabilities.GetLSP().InitParamsOverride == nil {
		t.Fatal("InitParamsOverride is nil after update")
	}
	tsserverPath, ok := updated.Manifest.Capabilities.GetLSP().InitParamsOverride["tsserver.path"]
	if !ok {
		t.Fatal("tsserver.path not found in InitParamsOverride")
	}
	if tsserverPath != "/usr/local/lib/node_modules/typescript" {
		t.Errorf("tsserver.path = %v, want /usr/local/lib/node_modules/typescript", tsserverPath)
	}
}

func TestHandleUpdate_LSPConfig_BoolFlags(t *testing.T) {
	h := testHandler(t)
	ext := makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)
	ext.Manifest.Capabilities = &Capabilities{LSP: &LSPConfig{
		Command:   "gopls",
		Args:      []string{"serve"},
		FileTypes: []LSPFileType{{Extension: "go", LanguageID: "go"}},
		Language:  "go",
	}}
	if err := h.store.Create(ext); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Update editor_enabled, tool_calls_enabled and chat_diagnostics_enabled
	body := map[string]any{
		"manifest": map[string]any{
			"capabilities": map[string]any{
				"lsp": map[string]any{
					"editor_enabled":           false,
					"tool_calls_enabled":       true,
					"chat_diagnostics_enabled": true,
				},
			},
		},
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/api/extensions/test-ext", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleUpdate(w, req, "test-ext")

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}

	updated, err := h.store.ExtensionByID("test-ext")
	if err != nil {
		t.Fatalf("ExtensionByID: %v", err)
	}
	lspCfg := updated.Manifest.Capabilities.GetLSP()
	if lspCfg == nil {
		t.Fatal("LSP config is nil after update")
	}
	if lspCfg.EditorEnabled == nil {
		t.Fatal("EditorEnabled is nil after update")
	}
	if *lspCfg.EditorEnabled {
		t.Error("EditorEnabled = true, want false")
	}
	if lspCfg.ToolCallsEnabled == nil {
		t.Fatal("ToolCallsEnabled is nil after update")
	}
	if !*lspCfg.ToolCallsEnabled {
		t.Error("ToolCallsEnabled = false, want true")
	}
	if lspCfg.ChatDiagnosticsEnabled == nil || !*lspCfg.ChatDiagnosticsEnabled {
		t.Error("ChatDiagnosticsEnabled = nil or false, want true (opting in must land)")
	}

	// And back off: an explicit false has to overwrite the stored true, or the Settings
	// toggle could be switched on but never off.
	off, _ := json.Marshal(map[string]any{
		"manifest": map[string]any{"capabilities": map[string]any{
			"lsp": map[string]any{"chat_diagnostics_enabled": false},
		}},
	})
	offReq := httptest.NewRequest(http.MethodPut, "/api/extensions/test-ext", bytes.NewReader(off))
	offReq.Header.Set("Content-Type", "application/json")
	offW := httptest.NewRecorder()
	h.HandleUpdate(offW, offReq, "test-ext")
	if offW.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", offW.Code)
	}
	switched, err := h.store.ExtensionByID("test-ext")
	if err != nil {
		t.Fatalf("ExtensionByID: %v", err)
	}
	if got := switched.Manifest.Capabilities.GetLSP(); got.ChatDiagnosticsEnabled == nil || *got.ChatDiagnosticsEnabled {
		t.Error("ChatDiagnosticsEnabled = nil or true, want false (an explicit false must land)")
	}
}

func TestHandleUpdate_LSPConfig_BoolFlags_PartialUpdate(t *testing.T) {
	h := testHandler(t)
	ext := makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)
	falseVal := false
	ext.Manifest.Capabilities = &Capabilities{LSP: &LSPConfig{
		Command:                "gopls",
		Args:                   []string{"serve"},
		FileTypes:              []LSPFileType{{Extension: "go", LanguageID: "go"}},
		Language:               "go",
		EditorEnabled:          &falseVal,
		ToolCallsEnabled:       &falseVal,
		ChatDiagnosticsEnabled: &falseVal,
	}}
	if err := h.store.Create(ext); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Update only editor_enabled (tool_calls_enabled stays false)
	body := map[string]any{
		"manifest": map[string]any{
			"capabilities": map[string]any{
				"lsp": map[string]any{
					"editor_enabled": true,
				},
			},
		},
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/api/extensions/test-ext", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleUpdate(w, req, "test-ext")

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}

	updated, err := h.store.ExtensionByID("test-ext")
	if err != nil {
		t.Fatalf("ExtensionByID: %v", err)
	}
	lspCfg := updated.Manifest.Capabilities.GetLSP()
	if lspCfg == nil {
		t.Fatal("LSP config is nil after update")
	}
	if lspCfg.EditorEnabled == nil || !*lspCfg.EditorEnabled {
		t.Error("EditorEnabled should be true after update")
	}
	if lspCfg.ToolCallsEnabled == nil || *lspCfg.ToolCallsEnabled {
		t.Error("ToolCallsEnabled should still be false (not in request)")
	}
	if lspCfg.ChatDiagnosticsEnabled == nil || *lspCfg.ChatDiagnosticsEnabled {
		t.Error("ChatDiagnosticsEnabled should still be false (not in request)")
	}
}

func TestHandleUpdate_LSPConfig_CreateNilLSP(t *testing.T) {
	h := testHandler(t)
	ext := makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)
	// No LSP config initially
	if err := h.store.Create(ext); err != nil {
		t.Fatalf("Create: %v", err)
	}

	body := map[string]any{
		"manifest": map[string]any{
			"capabilities": map[string]any{
				"lsp": map[string]any{
					"command":  "my-lsp",
					"language": "mylang",
					"file_types": []any{
						map[string]any{"extension": "mylang", "language_id": "mylang"},
					},
					"initParamsOverride": map[string]any{
						"customOption": true,
					},
				},
			},
		},
	}
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/api/extensions/test-ext", bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()

	h.HandleUpdate(w, req, "test-ext")

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}

	updated, err := h.store.ExtensionByID("test-ext")
	if err != nil {
		t.Fatalf("ExtensionByID: %v", err)
	}
	if updated.Manifest.Capabilities.GetLSP() == nil {
		t.Fatal("LSP config is nil after update")
	}
	if updated.Manifest.Capabilities.GetLSP().Command != "my-lsp" {
		t.Errorf("Command = %q, want my-lsp", updated.Manifest.Capabilities.GetLSP().Command)
	}
}

// putUpdate sends a PUT /api/extensions/{id} body and returns the recorder.
func putUpdate(t *testing.T, h *ExtensionHandler, id string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	bodyBytes, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPut, "/api/extensions/"+id, bytes.NewReader(bodyBytes))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleUpdate(w, req, id)
	return w
}

// TestHandleUpdate_RejectsSandboxWidening: an update must refuse mounts that escape the app's own
// host roots and capabilities that reach past the container, naming the offending value and
// persisting nothing.
func TestHandleUpdate_RejectsSandboxWidening(t *testing.T) {
	mountsBody := func(host, container, mode string) map[string]any {
		return map[string]any{
			"sandbox_config": map[string]any{
				"mounts": []any{map[string]any{"host_path": host, "container_path": container, "mode": mode}},
			},
		}
	}
	capsBody := func(caps ...string) map[string]any {
		return map[string]any{"sandbox_config": map[string]any{"capabilities": caps}}
	}

	cases := []struct {
		name    string
		body    map[string]any
		wantMsg string
	}{
		{"mounting the host root read-write", mountsBody("/", "/host", "rw"), `mount host path "/"`},
		{"mounting outside the allowlist", mountsBody("/etc", "/etc", "rw"), "/etc"},
		{"host path traversal", mountsBody("/tmp/../etc", "/etc", "ro"), "'..'"},
		{"relative host path", mountsBody("etc", "/etc", "ro"), "not absolute"},
		{"container path with ':' (spec rewrite)", mountsBody("/tmp/whatever", "/workspace:rw", "ro"), "/workspace:rw"},
		{"container path with ',' (options rewrite)", mountsBody("/tmp/whatever", "/workspace,rw", "ro"), "/workspace,rw"},
		{"container path traversal", mountsBody("/tmp/whatever", "/mnt/../../etc", "ro"), "'..'"},
		{"capability shaped like a flag", capsBody("--privileged"), "invalid"},
		{"two capabilities in one value", capsBody("SYS_ADMIN ALL"), "invalid"},
		{"capability with a separator", capsBody("SYS_ADMIN,ALL"), "invalid"},
		{"empty capability", capsBody(""), "empty"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := testHandler(t)
			if err := h.store.Create(makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)); err != nil {
				t.Fatalf("Create: %v", err)
			}

			w := putUpdate(t, h, "test-ext", tc.body)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body: %s)", w.Code, w.Body.String())
			}
			var apiErr struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &apiErr); err != nil {
				t.Fatalf("decode error body %q: %v", w.Body.String(), err)
			}
			if !strings.Contains(apiErr.Error, tc.wantMsg) {
				t.Errorf("error %q does not name %q", apiErr.Error, tc.wantMsg)
			}

			// Nothing was persisted — a rejected value must not linger in the DB
			// to be re-read by the next container create.
			got, err := h.store.ExtensionByID("test-ext")
			if err != nil {
				t.Fatalf("ExtensionByID: %v", err)
			}
			if len(got.SandboxConfig.Mounts) != 0 {
				t.Errorf("mounts were persisted: %+v", got.SandboxConfig.Mounts)
			}
			if len(got.SandboxConfig.Capabilities) != 0 {
				t.Errorf("capabilities were persisted: %v", got.SandboxConfig.Capabilities)
			}
		})
	}

	// A capability *name* is not what this refuses: the grant lands in a gVisor guest
	// that started from --cap-drop ALL, so SYS_ADMIN is stored like CHOWN. What is stored
	// with it is checked by the container's own posture test
	// (TestBuildExtensionCreateArgs_CapabilityPosture), which pins the runtime pairing the
	// grant assumes.
	t.Run("a plain capability name is accepted and stored", func(t *testing.T) {
		h := testHandler(t)
		if err := h.store.Create(makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)); err != nil {
			t.Fatalf("Create: %v", err)
		}
		w := putUpdate(t, h, "test-ext", capsBody("SYS_ADMIN", "SYS_PTRACE", "CHOWN"))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body.String())
		}
		got, err := h.store.ExtensionByID("test-ext")
		if err != nil {
			t.Fatalf("ExtensionByID: %v", err)
		}
		if len(got.SandboxConfig.Capabilities) != 3 || got.SandboxConfig.Capabilities[0] != "SYS_ADMIN" {
			t.Errorf("capabilities = %v, want the three requested names as given", got.SandboxConfig.Capabilities)
		}
	})
}

// TestHandleUpdate_AcceptsAllowedSandboxAdditions keeps the legitimate case
// working: a mount inside the app's own roots (the temp dir is allowlisted by
// default) and a harmless capability are stored as requested.
func TestHandleUpdate_AcceptsAllowedSandboxAdditions(t *testing.T) {
	h := testHandler(t)
	if err := h.store.Create(makeTestExt("test-ext", "test-extension", ExtensionTypeLSP)); err != nil {
		t.Fatalf("Create: %v", err)
	}
	src := filepath.Join(t.TempDir(), "node_modules")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}

	w := putUpdate(t, h, "test-ext", map[string]any{
		"sandbox_config": map[string]any{
			"mounts": []any{map[string]any{
				"host_path": src, "container_path": "/workspace/node_modules", "mode": "ro",
			}},
			"capabilities": []string{"NET_BIND_SERVICE"},
		},
	})

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %s)", w.Code, w.Body.String())
	}
	got, err := h.store.ExtensionByID("test-ext")
	if err != nil {
		t.Fatalf("ExtensionByID: %v", err)
	}
	if len(got.SandboxConfig.Mounts) != 1 || got.SandboxConfig.Mounts[0].ContainerPath != "/workspace/node_modules" {
		t.Errorf("mounts = %+v, want the allowed mount stored", got.SandboxConfig.Mounts)
	}
	if len(got.SandboxConfig.Capabilities) != 1 || got.SandboxConfig.Capabilities[0] != "NET_BIND_SERVICE" {
		t.Errorf("capabilities = %v, want NET_BIND_SERVICE stored", got.SandboxConfig.Capabilities)
	}
}
