package api

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"mike/backend/crypto"
	"mike/backend/types"
)

// A sandbox image that names no registry ("ubuntu:24.04") breaks every later sandbox start, and a
// rejected write must not half-update the row, so both write paths answer the same way: 400 naming the
// rule, and the row left holding what it had.
func TestProjectWritesRefuseAnUnqualifiedSandboxImage(t *testing.T) {
	isolation := false
	const usable = "docker.io/library/ubuntu:24.04"

	cases := []struct {
		name   string
		seeded string // what the row holds before the request
		wantOK int    // the status a usable ref earns on this path
		write  func(t *testing.T, image string) (int, string, string)
	}{
		{
			name:   "create",
			seeded: "",
			wantOK: http.StatusCreated,
			write: func(t *testing.T, image string) (int, string, string) {
				h, _ := testProjectHandler(t)
				repo := t.TempDir()
				createBareRepo(t, repo)
				proj, code, msg := h.createProjectFromRequest(types.CreateProjectRequest{
					Path:                    repo,
					Name:                    "img-proj",
					SandboxEnabled:          true,
					SandboxNetworkIsolation: &isolation,
					SandboxImage:            image,
				}, folderNotWritten)
				stored := ""
				if proj != nil {
					stored = proj.SandboxImage
				}
				return code, msg, stored
			},
		},
		{
			name:   "update",
			seeded: usable,
			wantOK: http.StatusOK,
			write: func(t *testing.T, image string) (int, string, string) {
				h, projID := testProjectHandler(t)
				if err := h.store.UpdateProjectSandboxImage(projID, usable); err != nil {
					t.Fatalf("seed image: %v", err)
				}
				mux := http.NewServeMux()
				mux.HandleFunc("/api/projects/{projectID}", h.HandleByID)
				body, err := json.Marshal(map[string]string{"sandbox_image": image})
				if err != nil {
					t.Fatal(err)
				}
				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/projects/"+projID, strings.NewReader(string(body))))
				p, err := h.store.Project(projID)
				if err != nil {
					t.Fatalf("read the row back: %v", err)
				}
				return rr.Code, rr.Body.String(), p.SandboxImage
			},
		},
	}

	refs := []struct {
		image string
		ok    bool
	}{
		{"ubuntu:24.04", false},
		{"alpine/git", false},
		{"sandbox-getmike.dev", false},
		{usable, true},
		{"quay.io/o/r:1", true},
	}
	for _, tc := range cases {
		for _, ref := range refs {
			t.Run(tc.name+"/"+ref.image, func(t *testing.T) {
				code, msg, stored := tc.write(t, ref.image)
				if ref.ok {
					if code != tc.wantOK {
						t.Fatalf("usable ref %q: status = %d (%s), want %d", ref.image, code, msg, tc.wantOK)
					}
					if stored != ref.image {
						t.Errorf("stored image = %q, want the configured ref %q", stored, ref.image)
					}
					return
				}
				if code != http.StatusBadRequest {
					t.Fatalf("unusable ref %q: status = %d (%s), want 400", ref.image, code, msg)
				}
				if !strings.Contains(msg, "fully qualified") {
					t.Errorf("message = %q, want it to say the image must be fully qualified", msg)
				}
				if stored != tc.seeded {
					t.Errorf("a refused %q left the row holding %q, want %q", ref.image, stored, tc.seeded)
				}
			})
		}
	}
}

// A forwarded port's bind address is checked for shape and canonicalized by the one validator both write
// paths call: 0.0.0.0 is stored as "", because that is what "every interface" means everywhere else, and a
// refused value leaves the row exactly as it was.
func TestProjectWritesValidateAndCanonicalizeForwardPorts(t *testing.T) {
	isolation := false
	seededPorts := []types.PortForward{{ContainerPort: 3000}}

	cases := []struct {
		name   string
		seeded []types.PortForward
		wantOK int
		write  func(t *testing.T, ports []types.PortForward) (int, string, []types.PortForward)
	}{
		{
			name:   "create",
			seeded: nil,
			wantOK: http.StatusCreated,
			write: func(t *testing.T, ports []types.PortForward) (int, string, []types.PortForward) {
				h, _ := testProjectHandler(t)
				repo := t.TempDir()
				createBareRepo(t, repo)
				proj, code, msg := h.createProjectFromRequest(types.CreateProjectRequest{
					Path:                    repo,
					Name:                    "fwd-proj",
					SandboxEnabled:          true,
					SandboxNetworkIsolation: &isolation,
					SandboxForwardPorts:     ports,
				}, folderNotWritten)
				if proj == nil {
					return code, msg, nil
				}
				return code, msg, proj.ForwardPorts
			},
		},
		{
			name:   "update",
			seeded: seededPorts,
			wantOK: http.StatusOK,
			write: func(t *testing.T, ports []types.PortForward) (int, string, []types.PortForward) {
				h, projID := testProjectHandler(t)
				if err := h.store.UpdateProjectSandboxForwardPorts(projID, seededPorts); err != nil {
					t.Fatalf("seed forward ports: %v", err)
				}
				mux := http.NewServeMux()
				mux.HandleFunc("/api/projects/{projectID}", h.HandleByID)
				body, err := json.Marshal(map[string]any{"sandbox_forward_ports": ports})
				if err != nil {
					t.Fatal(err)
				}
				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/projects/"+projID, strings.NewReader(string(body))))
				p, err := h.store.Project(projID)
				if err != nil {
					t.Fatalf("read the row back: %v", err)
				}
				return rr.Code, rr.Body.String(), p.ForwardPorts
			},
		},
	}

	ports := []struct {
		name string
		send []types.PortForward
		// want is nil for a value the validator must refuse.
		want []types.PortForward
	}{
		{"container port only", []types.PortForward{{ContainerPort: 3000}}, []types.PortForward{{ContainerPort: 3000}}},
		{"explicit wildcard stored as empty", []types.PortForward{{ContainerPort: 3000, HostIP: "0.0.0.0"}}, []types.PortForward{{ContainerPort: 3000}}},
		{"IPv6 wildcard stored as empty", []types.PortForward{{ContainerPort: 3000, HostIP: "::"}}, []types.PortForward{{ContainerPort: 3000}}},
		{"LAN address kept", []types.PortForward{{ContainerPort: 80, HostIP: "192.168.1.100"}}, []types.PortForward{{ContainerPort: 80, HostIP: "192.168.1.100"}}},
		{"loopback is the user's choice", []types.PortForward{{ContainerPort: 3000, HostIP: "127.0.0.1"}}, []types.PortForward{{ContainerPort: 3000, HostIP: "127.0.0.1"}}},
		{"a second port asking for every interface", []types.PortForward{{ContainerPort: 8080, HostIP: "192.168.1.100"}, {ContainerPort: 9000, HostIP: "0.0.0.0"}}, []types.PortForward{{ContainerPort: 8080, HostIP: "192.168.1.100"}, {ContainerPort: 9000}}},
		{"a hostname is not a bind address", []types.PortForward{{ContainerPort: 3000, HostIP: "saturn.lan"}}, nil},
		{"a port inside the address", []types.PortForward{{ContainerPort: 3000, HostIP: "192.168.1.100:8080"}}, nil},
		{"no container port", []types.PortForward{{ContainerPort: 0}}, nil},
		{"a port above the range", []types.PortForward{{ContainerPort: 70000}}, nil},
	}
	for _, tc := range cases {
		for _, p := range ports {
			t.Run(tc.name+"/"+p.name, func(t *testing.T) {
				code, msg, stored := tc.write(t, p.send)
				shown := func(ports []types.PortForward) string { return fmt.Sprintf("%+v", ports) }
				if p.want == nil {
					if code != http.StatusBadRequest {
						t.Fatalf("%s: status = %d (%s), want 400", p.name, code, msg)
					}
					if shown(stored) != shown(tc.seeded) {
						t.Errorf("a refused %s wrote %s, want the row left as %s", p.name, shown(stored), shown(tc.seeded))
					}
					return
				}
				if code != tc.wantOK {
					t.Fatalf("%s: status = %d (%s), want %d", p.name, code, msg, tc.wantOK)
				}
				if shown(stored) != shown(p.want) {
					t.Errorf("stored ports = %s, want %s", shown(stored), shown(p.want))
				}
			})
		}
	}
}

// TestApplyPricingPricesEachModelAgainstItsProvider is the pricing table: a message is priced by the
// provider row its message names, that provider's model row overrides it field by field, an agent
// provider prices nothing, and the project totals are the sum of the per-model rows rather than one
// model's answer read twice. The wire keys are asserted alongside the numbers because the stats panel
// reads the cost and the kWh out of them.
func TestApplyPricingPricesEachModelAgainstItsProvider(t *testing.T) {
	// kwh converts the cumulative generation time a message records into the energy the provider's
	// wattage drew while it ran.
	kwh := func(watts float64, ms int) float64 { return watts * float64(ms) / 3_600_000_000 }

	// msg is the one message shape every case uses: 900 uncached input, 100 cache-read and 500
	// generated tokens over 5s of generation.
	msg := func(taskID, model, provider string) pricingMessage {
		return pricingMessage{
			taskID: taskID, model: model, provider: provider,
			promptTokens: 1000, predictedTokens: 500, cacheTokens: 100,
			promptMs: 1000, predictedMs: 5000,
		}
	}

	apiPrices := func(id int) types.Provider {
		return types.Provider{
			ID: id, Name: "prov-x", DisplayName: "Provider X",
			URL:        "http://localhost:8080/v1",
			InputPrice: 3.0, OutputPrice: 5.0, CacheReadPrice: 1.0,
		}
	}
	withPower := func(p types.Provider, watts, perKwh float64) types.Provider {
		p.PowerConsumptionW = watts
		p.ElectricityCostPerKwh = perKwh
		return p
	}

	for _, tt := range []struct {
		name      string
		messages  []pricingMessage
		providers []types.Provider
		// wantModels is the per-model answer; wantCost/wantKwh the project totals.
		wantModels    map[string]pricingModelWant
		wantTotalCost float64
		wantTotalKwh  float64
	}{
		{
			name:      "a provider prices each token family it quotes",
			messages:  []pricingMessage{msg("task-1", "model-a", "1")},
			providers: []types.Provider{apiPrices(1)},
			// (900 * 3 + 100 * 1 + 500 * 5) / 1M
			wantModels:    map[string]pricingModelWant{"model-a": {cost: 0.0053}},
			wantTotalCost: 0.0053,
		},
		{
			name:          "generation time at a wattage costs electricity",
			messages:      []pricingMessage{msg("task-1", "model-a", "1")},
			providers:     []types.Provider{withPower(apiPrices(1), 500.0, 0.12)},
			wantModels:    map[string]pricingModelWant{"model-a": {cost: 0.0053 + kwh(500.0, 5000)*0.12, powerKwh: kwh(500.0, 5000)}},
			wantTotalCost: 0.0053 + kwh(500.0, 5000)*0.12,
			wantTotalKwh:  kwh(500.0, 5000),
		},
		{
			name: "a provider with power but no electricity price records kWh and adds nothing",
			messages: []pricingMessage{
				msg("task-1", "model-a", "1"),
				// A second shape, so a total that read one model twice cannot pass.
				{taskID: "task-2", model: "model-b", provider: "2",
					promptTokens: 2000, predictedTokens: 300, cacheTokens: 200,
					promptMs: 2000, predictedMs: 3000},
			},
			providers: []types.Provider{
				withPower(apiPrices(1), 500.0, 0),
				{ID: 2, Name: "prov-y", DisplayName: "Provider Y", URL: "http://localhost:9090/v1",
					InputPrice: 1.0, OutputPrice: 2.0},
			},
			wantModels: map[string]pricingModelWant{
				"model-a": {cost: 0.0053, powerKwh: kwh(500.0, 5000)},
				// prov-y quotes no cache read: (1800 * 1 + 200 * 0 + 300 * 2) / 1M
				"model-b": {cost: 0.0024},
			},
			wantTotalCost: 0.0053 + 0.0024,
			wantTotalKwh:  kwh(500.0, 5000),
		},
		{
			name: "an agent provider prices nothing it is asked to price",
			// The ID matters: a provider is matched by its id, and one without an id is skipped
			// before the agent kind is ever read.
			messages: []pricingMessage{msg("task-1", "agent-model", "1")},
			providers: []types.Provider{withPower(types.Provider{
				ID: 1, Name: "my-agent", DisplayName: "My Agent", Kind: "agent",
				URL: "agent://my-agent",
			}, 500.0, 0.12)},
			wantModels:    map[string]pricingModelWant{"agent-model": {}},
			wantTotalCost: 0,
			wantTotalKwh:  0,
		},
		{
			name:     "a model row overrides its provider's prices",
			messages: []pricingMessage{msg("task-1", "model-a", "1")},
			providers: func() []types.Provider {
				p := withPower(apiPrices(1), 500.0, 0)
				inputP, outputP, cacheReadP := 6.0, 9.0, 2.0
				p.Models = []types.ModelConfig{{Name: "model-a", InputPrice: &inputP, OutputPrice: &outputP, CacheReadPrice: &cacheReadP}}
				return []types.Provider{p}
			}(),
			// (900 * 6 + 100 * 2 + 500 * 9) / 1M, and the provider's power still applies.
			wantModels:    map[string]pricingModelWant{"model-a": {cost: 0.0101, powerKwh: kwh(500.0, 5000)}},
			wantTotalCost: 0.0101,
			wantTotalKwh:  kwh(500.0, 5000),
		},
		{
			name:     "a model row overrides its provider's wattage",
			messages: []pricingMessage{msg("task-1", "model-a", "1")},
			providers: func() []types.Provider {
				p := withPower(apiPrices(1), 500.0, 0.12)
				modelPower := 1000.0
				p.Models = []types.ModelConfig{{Name: "model-a", PowerConsumptionW: &modelPower}}
				return []types.Provider{p}
			}(),
			wantModels:    map[string]pricingModelWant{"model-a": {cost: 0.0053 + kwh(1000.0, 5000)*0.12, powerKwh: kwh(1000.0, 5000)}},
			wantTotalCost: 0.0053 + kwh(1000.0, 5000)*0.12,
			wantTotalKwh:  kwh(1000.0, 5000),
		},
		{
			name:     "a model row that sets only cache_write_price leaves the rest to the provider",
			messages: []pricingMessage{msg("task-1", "model-a", "1")},
			providers: func() []types.Provider {
				p := withPower(apiPrices(1), 500.0, 0)
				cacheWriteP := 2.0
				p.Models = []types.ModelConfig{{Name: "model-a", CacheWritePrice: &cacheWriteP}}
				return []types.Provider{p}
			}(),
			// cache write replaces the input rate: (900 * 2 + 100 * 1 + 500 * 5) / 1M
			wantModels:    map[string]pricingModelWant{"model-a": {cost: 0.0044, powerKwh: kwh(500.0, 5000)}},
			wantTotalCost: 0.0044,
			wantTotalKwh:  kwh(500.0, 5000),
		},
		{
			// Only the price clamps; the counts the panel shows stay what was reported.
			name: "a cache report above the prompt count prices no input rather than crediting the model",
			messages: []pricingMessage{{taskID: "task-1", model: "model-a", provider: "1",
				promptTokens: 100, predictedTokens: 500, cacheTokens: 500,
				promptMs: 1000, predictedMs: 5000}},
			providers: []types.Provider{apiPrices(1)},
			// (0 * 3 + 500 * 1 + 500 * 5) / 1M
			wantModels:    map[string]pricingModelWant{"model-a": {cost: 0.003}},
			wantTotalCost: 0.003,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h, projID, s := testProjectHandlerWithStore(t)
			for _, m := range tt.messages {
				createTestTaskWithMessages(t, s, projID, m.taskID, m.model, m.provider,
					m.promptTokens, m.predictedTokens, m.cacheTokens, m.promptMs, m.predictedMs)
			}
			cfg, err := h.configStore.Config()
			if err != nil {
				t.Fatalf("read config: %v", err)
			}
			cfg.Providers = tt.providers
			h.configStore.UpdateConfig(cfg)

			stats, err := h.store.ProjectStats(projID)
			if err != nil {
				t.Fatalf("get stats: %v", err)
			}
			h.applyPricing(stats)

			if len(stats.ByModel) != len(tt.wantModels) {
				t.Fatalf("%d model rows, want %d: %+v", len(stats.ByModel), len(tt.wantModels), stats.ByModel)
			}
			for _, m := range stats.ByModel {
				want, ok := tt.wantModels[m.ModelName]
				if !ok {
					t.Fatalf("stats answered a row for %q, which this case did not write", m.ModelName)
				}
				floatApprox(t, m.Cost, want.cost, 0.0001)
				floatApprox(t, m.PowerKwh, want.powerKwh, 0.000001)
			}
			floatApprox(t, stats.TotalCost, tt.wantTotalCost, 0.0001)
			floatApprox(t, stats.TotalPowerKwh, tt.wantTotalKwh, 0.000001)

			// The stats panel reads these two keys out of the answer.
			data, err := json.Marshal(stats)
			if err != nil {
				t.Fatalf("marshal stats: %v", err)
			}
			for _, key := range []string{`"power_kwh"`, `"total_power_kwh"`, `"cost"`} {
				if !strings.Contains(string(data), key) {
					t.Errorf("stats JSON carries no %s: %s", key, data)
				}
			}
			var round types.ProjectStats
			if err := json.Unmarshal(data, &round); err != nil {
				t.Fatalf("unmarshal stats: %v", err)
			}
			floatApprox(t, round.TotalCost, tt.wantTotalCost, 0.0001)
			floatApprox(t, round.TotalPowerKwh, tt.wantTotalKwh, 0.000001)
		})
	}
}

// TestUpdateProjectCommitTrailerLine: the project's own line is written trimmed, cleared by the empty
// string, left alone by a request that never mentions it, and refused with 400 when it holds a newline or
// is longer than the cap.
func TestUpdateProjectCommitTrailerLine(t *testing.T) {
	h, projID := testProjectHandler(t)
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/projects/{projectID}", h.HandleByID)

	put := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/projects/"+projID, strings.NewReader(body))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}
	stored := func() string {
		t.Helper()
		p, err := h.store.Project(projID)
		if err != nil {
			t.Fatalf("get project: %v", err)
		}
		return p.CommitAssistedByLine
	}

	rr := put(`{"commit_assisted_by_line":"  Co-authored-by: Jane <jane@example.com>  "}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT the line: status = %d, want 200 (%s)", rr.Code, rr.Body.String())
	}
	var answered types.Project
	if err := json.Unmarshal(rr.Body.Bytes(), &answered); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	const typed = "Co-authored-by: Jane <jane@example.com>"
	if answered.CommitAssistedByLine != typed {
		t.Errorf("the response carries %q, want %q", answered.CommitAssistedByLine, typed)
	}
	if stored() != typed {
		t.Errorf("stored %q, want %q", stored(), typed)
	}

	if rr := put(`{"name":"Renamed"}`); rr.Code != http.StatusOK {
		t.Fatalf("PUT name: status = %d (%s)", rr.Code, rr.Body.String())
	}
	if got := stored(); got != typed {
		t.Errorf("an update that never mentioned the line changed it to %q", got)
	}

	if rr := put(`{"commit_assisted_by_line":""}`); rr.Code != http.StatusOK {
		t.Fatalf("clear the line: status = %d (%s)", rr.Code, rr.Body.String())
	}
	if got := stored(); got != "" {
		t.Errorf("the empty string stored %q, want the default asked for", got)
	}

	for _, refused := range []string{
		`{"commit_assisted_by_line":"Assisted-by: X\nSigned-off-by: nobody"}`,
		`{"commit_assisted_by_line":"` + strings.Repeat("x", 256) + `"}`,
	} {
		if rr := put(refused); rr.Code != http.StatusBadRequest {
			t.Errorf("PUT %.40q: status = %d, want 400", refused, rr.Code)
		}
		if got := stored(); got != "" {
			t.Errorf("PUT %.40q wrote %q, want the stored answer untouched", refused, got)
		}
	}
}

// TestUpdateProjectPushLane: the push answers are written, left alone by a request that never names
// them, and read back; the token is sealed where it lies, so the response says only that one exists —
// never the token, and never the sealed bytes either.
func TestUpdateProjectPushLane(t *testing.T) {
	h, projID, s := testProjectHandlerWithStore(t)
	box, err := crypto.New("push-lane-test-passphrase", bytes.Repeat([]byte("p"), crypto.SaltSize))
	if err != nil {
		t.Fatalf("derive a box: %v", err)
	}
	h.secrets = s.NewProjectSecrets(box)
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/projects/{projectID}", h.HandleByID)

	put := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/api/projects/"+projID, strings.NewReader(body))
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, req)
		return rr
	}
	stored := func() *types.Project {
		t.Helper()
		p, err := s.Project(projID)
		if err != nil {
			t.Fatalf("get project: %v", err)
		}
		return p
	}

	rr := put(`{"push_instead_of_merge":true,"github_draft_pr":true}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT the push answers: status = %d (%s)", rr.Code, rr.Body.String())
	}
	var answered types.Project
	if err := json.Unmarshal(rr.Body.Bytes(), &answered); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !answered.PushInsteadOfMerge || !answered.GithubDraftPR {
		t.Errorf("the response carries %v/%v, want on/on", answered.PushInsteadOfMerge, answered.GithubDraftPR)
	}
	if row := stored(); !row.PushInsteadOfMerge || !row.GithubDraftPR {
		t.Errorf("stored %v/%v, want on/on", row.PushInsteadOfMerge, row.GithubDraftPR)
	}

	if rr := put(`{"name":"Renamed"}`); rr.Code != http.StatusOK {
		t.Fatalf("PUT name: status = %d (%s)", rr.Code, rr.Body.String())
	}
	if row := stored(); !row.PushInsteadOfMerge || !row.GithubDraftPR {
		t.Errorf("an update that never named the push answers changed them to %v/%v", row.PushInsteadOfMerge, row.GithubDraftPR)
	}

	const token = "ghp_0123456789abcdef0123456789abcdef0123"
	rr = put(`{"github_token":"` + token + `"}`)
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT the token: status = %d (%s)", rr.Code, rr.Body.String())
	}
	if row := stored(); !row.GithubTokenSet {
		t.Error("the row says no token is stored")
	}
	body := rr.Body.String()
	if !strings.Contains(body, `"github_token_set":true`) {
		t.Errorf("the response omits the answer it owes: %s", body)
	}
	if opened, ok := h.secrets.GitHubToken(projID); !ok || opened != token {
		t.Errorf("the stored token opens as %q/%v", opened, ok)
	}
	var sealedColumn string
	if err := s.QueryRow(`SELECT github_token FROM projects WHERE id = ?`, func(row *sql.Row) error {
		return row.Scan(&sealedColumn)
	}, projID); err != nil {
		t.Fatalf("read the token column: %v", err)
	}
	if strings.Contains(body, token) || strings.Contains(body, sealedColumn) {
		t.Errorf("the response carried the token, or its sealed form: %s", body)
	}

	if rr := put(`{"github_token":""}`); rr.Code != http.StatusOK {
		t.Fatalf("clear the token: status = %d (%s)", rr.Code, rr.Body.String())
	}
	if row := stored(); row.GithubTokenSet {
		t.Error("after clearing, the row still says a token is stored")
	}

	for _, refused := range []string{
		`{"github_token":"ghp_has\na newline"}`,
		`{"github_token":"` + strings.Repeat("x", 513) + `"}`,
	} {
		if rr := put(refused); rr.Code != http.StatusBadRequest {
			t.Errorf("PUT %.40q: status = %d, want 400", refused, rr.Code)
		}
		if row := stored(); row.GithubTokenSet {
			t.Errorf("PUT %.40q stored a token, want the stored answer untouched", refused)
		}
	}
}

// TestProjectWritesValidateAndCanonicalizeNetworkAllowlist: the allow-list is canonicalized where it
// is accepted and refused entries leave the row untouched, on both the create and the update lane.
func TestProjectWritesValidateAndCanonicalizeNetworkAllowlist(t *testing.T) {
	isolation := false
	seededRules := []types.SandboxNetworkRule{"seed.example.com"}

	cases := []struct {
		name   string
		seeded []types.SandboxNetworkRule
		wantOK int
		write  func(t *testing.T, rules []types.SandboxNetworkRule) (int, string, []types.SandboxNetworkRule)
	}{
		{
			name:   "create",
			seeded: nil,
			wantOK: http.StatusCreated,
			write: func(t *testing.T, rules []types.SandboxNetworkRule) (int, string, []types.SandboxNetworkRule) {
				h, _ := testProjectHandler(t)
				repo := t.TempDir()
				createBareRepo(t, repo)
				proj, code, msg := h.createProjectFromRequest(types.CreateProjectRequest{
					Path:                    repo,
					Name:                    "net-proj",
					SandboxEnabled:          true,
					SandboxNetworkIsolation: &isolation,
					SandboxNetworkAllowlist: rules,
				}, folderNotWritten)
				if proj == nil {
					return code, msg, nil
				}
				return code, msg, proj.SandboxNetworkAllowlist
			},
		},
		{
			name:   "update",
			seeded: seededRules,
			wantOK: http.StatusOK,
			write: func(t *testing.T, rules []types.SandboxNetworkRule) (int, string, []types.SandboxNetworkRule) {
				h, projID := testProjectHandler(t)
				if err := h.store.UpdateProjectSandboxNetworkAllowlist(projID, seededRules); err != nil {
					t.Fatalf("seed allow-list: %v", err)
				}
				mux := http.NewServeMux()
				mux.HandleFunc("/api/projects/{projectID}", h.HandleByID)
				body, err := json.Marshal(map[string]any{"sandbox_network_allowlist": rules})
				if err != nil {
					t.Fatal(err)
				}
				rr := httptest.NewRecorder()
				mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/projects/"+projID, strings.NewReader(string(body))))
				p, err := h.store.Project(projID)
				if err != nil {
					t.Fatalf("read the row back: %v", err)
				}
				return rr.Code, rr.Body.String(), p.SandboxNetworkAllowlist
			},
		},
	}

	values := []struct {
		name string
		send []types.SandboxNetworkRule
		// want is nil for a value the validator must refuse.
		want []types.SandboxNetworkRule
	}{
		{"a hostname folds to lowercase", []types.SandboxNetworkRule{"Example.COM"}, []types.SandboxNetworkRule{"example.com"}},
		{"a leftmost wildcard is kept", []types.SandboxNetworkRule{"*.CDN.example.com:443"}, []types.SandboxNetworkRule{"*.cdn.example.com:443"}},
		{"a network is stored masked", []types.SandboxNetworkRule{"192.168.5.9/16"}, []types.SandboxNetworkRule{"192.168.0.0/16"}},
		{"duplicates fold", []types.SandboxNetworkRule{"a.com", "A.COM", " "}, []types.SandboxNetworkRule{"a.com"}},
		{"a blank entry names nothing", []types.SandboxNetworkRule{""}, []types.SandboxNetworkRule{}},
		{"the loopback is refused", []types.SandboxNetworkRule{"127.0.0.1"}, nil},
		{"pasta's own gateway is refused", []types.SandboxNetworkRule{"10.0.2.2"}, nil},
		{"the whole internet is refused", []types.SandboxNetworkRule{"*"}, nil},
		{"a network swallowing the gateway is refused", []types.SandboxNetworkRule{"10.0.0.0/8"}, nil},
	}

	for _, tc := range cases {
		for _, v := range values {
			t.Run(tc.name+"/"+v.name, func(t *testing.T) {
				code, msg, stored := tc.write(t, v.send)
				shown := func(rules []types.SandboxNetworkRule) string { return fmt.Sprintf("%v", rules) }
				if v.want == nil {
					if code != http.StatusBadRequest {
						t.Fatalf("%s: status = %d (%s), want 400", v.name, code, msg)
					}
					if shown(stored) != shown(tc.seeded) {
						t.Errorf("a refused %s wrote %v, want the row left as %v", v.name, stored, tc.seeded)
					}
					return
				}
				if code != tc.wantOK {
					t.Fatalf("%s: status = %d (%s), want %d", v.name, code, msg, tc.wantOK)
				}
				if shown(stored) != shown(v.want) {
					t.Errorf("stored allow-list = %s, want %s", shown(stored), shown(v.want))
				}
			})
		}
	}

	// The update lane's other half: a body without the key leaves the stored list alone.
	h, projID := testProjectHandler(t)
	if err := h.store.UpdateProjectSandboxNetworkAllowlist(projID, seededRules); err != nil {
		t.Fatalf("seed allow-list: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/projects/{projectID}", h.HandleByID)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/projects/"+projID, strings.NewReader(`{"name":"renamed"}`)))
	if rr.Code != http.StatusOK {
		t.Fatalf("unrelated PUT: status = %d, want 200", rr.Code)
	}
	p, err := h.store.Project(projID)
	if err != nil {
		t.Fatalf("read the row back: %v", err)
	}
	if len(p.SandboxNetworkAllowlist) != 1 || p.SandboxNetworkAllowlist[0] != "seed.example.com" {
		t.Errorf("allow-list = %v after an unrelated PUT, want the seed untouched", p.SandboxNetworkAllowlist)
	}
}
