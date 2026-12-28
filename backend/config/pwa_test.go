package config

import (
	"net/http"
	"strings"
	"testing"
)

func TestNormalizePWAName(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "blank keeps the default", raw: "", want: ""},
		{name: "whitespace keeps the default", raw: " \t\n", want: ""},
		{name: "surrounding whitespace is removed", raw: "  Acme Board  ", want: "Acme Board"},
		{name: "unicode is accepted", raw: "Acme 看板", want: "Acme 看板"},
		{name: "embedded newline is refused", raw: "Acme\nBoard", wantErr: true},
		{name: "control character is refused", raw: "Acme\x00Board", wantErr: true},
		{name: "unicode line separator is refused", raw: "Acme\u2028Board", wantErr: true},
		{name: "overlong name is refused", raw: strings.Repeat("x", pwaNameMaxRunes+1), wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizePWAName(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("normalizePWAName(%q) = %q, want an error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizePWAName(%q): %v", tc.raw, err)
			}
			if got != tc.want {
				t.Errorf("normalizePWAName(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestPWANameConfigRoundTrip(t *testing.T) {
	cs := testConfigStore(t)
	srv := configServer(t, cs)

	configBody(t, srv, http.MethodPut, `{"pwa_name":"  Acme Board  "}`)
	cfg, err := cs.Config()
	if err != nil {
		t.Fatalf("get config: %v", err)
	}
	if cfg.PWAName != "Acme Board" {
		t.Fatalf("PWAName = %q, want Acme Board", cfg.PWAName)
	}
	if got := marshalConfigResponse(t, cs)["pwa_name"]; got != "Acme Board" {
		t.Errorf("config response pwa_name = %v, want Acme Board", got)
	}

	configBody(t, srv, http.MethodPut, `{}`)
	cfg, err = cs.Config()
	if err != nil {
		t.Fatalf("get config after unrelated save: %v", err)
	}
	if cfg.PWAName != "Acme Board" {
		t.Errorf("an unrelated save changed PWAName to %q", cfg.PWAName)
	}

	configBody(t, srv, http.MethodPut, `{"pwa_name":""}`)
	cfg, err = cs.Config()
	if err != nil {
		t.Fatalf("get config after reset: %v", err)
	}
	if cfg.PWAName != "" {
		t.Errorf("PWAName after reset = %q, want blank", cfg.PWAName)
	}
}

func TestPWANameRejectsInvalidValueWithoutWriting(t *testing.T) {
	cs := testConfigStore(t)
	before, err := cs.Config()
	if err != nil {
		t.Fatalf("get config: %v", err)
	}

	w := putConfigRaw(t, cs, `{"pwa_name":"Acme\nBoard"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body %s)", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "pwa_name") {
		t.Errorf("error %q does not name pwa_name", w.Body.String())
	}
	after, err := cs.Config()
	if err != nil {
		t.Fatalf("get config after rejection: %v", err)
	}
	if after.PWAName != before.PWAName {
		t.Errorf("rejected save changed PWAName from %q to %q", before.PWAName, after.PWAName)
	}
}
