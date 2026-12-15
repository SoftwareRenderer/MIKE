package config

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"

	"mike/backend/types"
)

// TestKeyboardShortcutsWithNoBindingReadsAsNil: the row holds the shortcuts object or nothing, and both
// ways of having no bindings read the same way — a store nobody wrote, and an object with every field nil
// saved into one. A stored all-default object would answer "keyboard_shortcuts": {} and hand the person
// an empty binding where they asked for the defaults.
func TestKeyboardShortcutsWithNoBindingReadsAsNil(t *testing.T) {
	for _, tc := range []struct {
		name string
		save bool
	}{
		{name: "never written"},
		{name: "an all-nil object saved", save: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := testConfigStore(t)
			if tc.save {
				cfg, err := cs.GetConfig()
				if err != nil {
					t.Fatalf("get config: %v", err)
				}
				cfg.KeyboardShortcuts = &types.KeyboardShortcuts{}
				if err := cs.UpdateConfig(cfg); err != nil {
					t.Fatalf("update config: %v", err)
				}
			}
			read, err := cs.GetConfig()
			if err != nil {
				t.Fatalf("get config: %v", err)
			}
			if read.KeyboardShortcuts != nil {
				t.Fatalf("expected nil KeyboardShortcuts with no binding set, got %+v", read.KeyboardShortcuts)
			}
		})
	}
}

// TestKeyboardShortcuts_RoundTrip covers every binding through the same two states, because they all
// ride one JSON column and share one rule: an explicit "" (disabled) must come back as "", not as nil.
// A nil means "unset", which hands the person back the default binding they switched off. The next test
// covers hide_hints, the one bool, and
// TestKeyboardShortcutsWithNoBindingReadsAsNil pins the all-nil normalization.
func TestKeyboardShortcuts_RoundTrip(t *testing.T) {
	bindings := []struct {
		name string
		// custom is a binding the frontend would never generate by default, so a
		// round-trip that silently fell back to the default would be caught.
		custom string
		set    func(ks *types.KeyboardShortcuts, v *string)
		get    func(ks *types.KeyboardShortcuts) *string
	}{
		{"create_task", "shift+k",
			func(ks *types.KeyboardShortcuts, v *string) { ks.CreateTask = v },
			func(ks *types.KeyboardShortcuts) *string { return ks.CreateTask }},
		{"create_task_submit", "shift+enter",
			func(ks *types.KeyboardShortcuts, v *string) { ks.CreateTaskSubmit = v },
			func(ks *types.KeyboardShortcuts) *string { return ks.CreateTaskSubmit }},
		{"open_terminal", "alt+shift+t",
			func(ks *types.KeyboardShortcuts, v *string) { ks.OpenTerminal = v },
			func(ks *types.KeyboardShortcuts) *string { return ks.OpenTerminal }},
		{"start_task", "shift+enter",
			func(ks *types.KeyboardShortcuts, v *string) { ks.StartTask = v },
			func(ks *types.KeyboardShortcuts) *string { return ks.StartTask }},
		{"toggle_fullscreen", "shift+alt+f",
			func(ks *types.KeyboardShortcuts, v *string) { ks.ToggleFullscreen = v },
			func(ks *types.KeyboardShortcuts) *string { return ks.ToggleFullscreen }},
		// A mouse binding (pseudo-key "click") rides the same column and the same
		// normalization as the keyboard ones.
		{"multi_select_click", "shift+click",
			func(ks *types.KeyboardShortcuts, v *string) { ks.MultiSelectClick = v },
			func(ks *types.KeyboardShortcuts) *string { return ks.MultiSelectClick }},
	}

	for _, b := range bindings {
		for _, mode := range []struct {
			label string
			value string
		}{{"custom binding", b.custom}, {"disabled", ""}} {
			t.Run(b.name+"/"+mode.label, func(t *testing.T) {
				cs := testConfigStore(t)
				cfg, err := cs.GetConfig()
				if err != nil {
					t.Fatalf("get config: %v", err)
				}

				// One binding per store: a lone field must survive on its own, which is what the
				// normalization step decides.
				ks := &types.KeyboardShortcuts{}
				b.set(ks, new(mode.value))
				cfg.KeyboardShortcuts = ks
				if err := cs.UpdateConfig(cfg); err != nil {
					t.Fatalf("update config: %v", err)
				}

				read, err := cs.GetConfig()
				if err != nil {
					t.Fatalf("get config: %v", err)
				}
				if read.KeyboardShortcuts == nil {
					t.Fatalf("%s=%q vanished: KeyboardShortcuts normalized to nil", b.name, mode.value)
				}
				got := b.get(read.KeyboardShortcuts)
				if got == nil {
					t.Fatalf("%s came back nil, want %q", b.name, mode.value)
				}
				if *got != mode.value {
					t.Errorf("%s = %q, want %q", b.name, *got, mode.value)
				}
			})
		}
	}
}

// TestKeyboardShortcutsHideHints covers the one boolean binding. Both values must come
// back present: hide_hints=false is a real preference (show the hints), so normalizing
// the struct to nil because it carries no key binding would drop it from API responses.
func TestKeyboardShortcutsHideHints(t *testing.T) {
	cs := testConfigStore(t)
	for _, want := range []bool{true, false} {
		cfg, err := cs.GetConfig()
		if err != nil {
			t.Fatalf("get config: %v", err)
		}
		cfg.KeyboardShortcuts = &types.KeyboardShortcuts{HideHints: new(want)}
		if err := cs.UpdateConfig(cfg); err != nil {
			t.Fatalf("update config: %v", err)
		}

		read, err := cs.GetConfig()
		if err != nil {
			t.Fatalf("get config: %v", err)
		}
		if read.KeyboardShortcuts == nil || read.KeyboardShortcuts.HideHints == nil {
			t.Fatalf("hide_hints=%t vanished (KeyboardShortcuts=%+v)", want, read.KeyboardShortcuts)
		}
		if *read.KeyboardShortcuts.HideHints != want {
			t.Errorf("hide_hints = %t, want %t", *read.KeyboardShortcuts.HideHints, want)
		}
	}
}

// TestHandleConfig_KeyboardShortcutsPut covers the three merge rules the PUT handler
// implements for the shortcuts object, from the stored side:
//
//   - a binding is kept as sent, including the empty string, which means "disabled";
//   - a binding ABSENT from the PUT body is reset to its default (nil), because the SPA
//     always sends the full set — a partial body is a reset, not a patch;
//   - so "c" then "" must land on disabled, not on the default.
func TestHandleConfig_KeyboardShortcutsPut(t *testing.T) {
	cases := []struct {
		name   string
		bodies []string
		check  func(t *testing.T, ks *types.KeyboardShortcuts)
	}{
		{
			name:   "custom binding is stored as sent",
			bodies: []string{`{"keyboard_shortcuts":{"create_task":"shift+k"}}`},
			check: func(t *testing.T, ks *types.KeyboardShortcuts) {
				requireBinding(t, "create_task", ks, new("shift+k"))
			},
		},
		{
			name: "empty string disables rather than unsetting",
			bodies: []string{
				`{"keyboard_shortcuts":{"create_task":"c"}}`,
				`{"keyboard_shortcuts":{"create_task":""}}`,
			},
			check: func(t *testing.T, ks *types.KeyboardShortcuts) {
				requireBinding(t, "create_task", ks, new(""))
			},
		},
		{
			name: "bindings missing from the body reset to default",
			bodies: []string{
				`{"keyboard_shortcuts":{"create_task":"shift+k","create_task_submit":"shift+enter","open_terminal":"alt+shift+t"}}`,
				`{"keyboard_shortcuts":{"create_task":"c"}}`,
			},
			check: func(t *testing.T, ks *types.KeyboardShortcuts) {
				requireBinding(t, "create_task", ks, new("c"))
				requireBinding(t, "create_task_submit", ks, nil)
				requireBinding(t, "open_terminal", ks, nil)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cs := testConfigStore(t)
			putConfig(t, cs, tc.bodies...)

			read, err := cs.GetConfig()
			if err != nil {
				t.Fatalf("get config: %v", err)
			}
			if read.KeyboardShortcuts == nil {
				t.Fatalf("shortcuts vanished after PUT %v", tc.bodies)
			}
			tc.check(t, read.KeyboardShortcuts)
		})
	}
}

// requireBinding asserts a binding's stored state: want nil means "unset" (absent from the
// object), want non-nil means present with that exact value — including "".
func requireBinding(t *testing.T, name string, ks *types.KeyboardShortcuts, want *string) {
	t.Helper()

	fields := map[string]*string{
		"create_task":        ks.CreateTask,
		"create_task_submit": ks.CreateTaskSubmit,
		"open_terminal":      ks.OpenTerminal,
		"start_task":         ks.StartTask,
		"toggle_fullscreen":  ks.ToggleFullscreen,
	}
	got, ok := fields[name]
	if !ok {
		t.Fatalf("unknown binding %q", name)
	}
	switch {
	case want == nil && got != nil:
		t.Errorf("%s = %q, want unset (default)", name, *got)
	case want != nil && got == nil:
		t.Errorf("%s is unset, want %q", name, *want)
	case want != nil && *got != *want:
		t.Errorf("%s = %q, want %q", name, *got, *want)
	}
}

// TestHandleConfig_KeyboardShortcutsWireFormat covers what the SPA reads back after a partial PUT,
// which the stored-side table above cannot see:
//
//   - the bindings it sent come back by their JSON names;
//   - a binding it did not send is OMITTED from the object (not null, not ""), so the client
//     falls through to its own default instead of rendering an empty key;
//   - touching keyboard_shortcuts must not change the rest of the config — the seeded provider and
//     worker pair have to survive, because PUT is a partial update.
func TestHandleConfig_KeyboardShortcutsWireFormat(t *testing.T) {
	cs := testConfigStore(t)
	putConfig(t, cs,
		`{"providers":[{"id":1,"url":"http://neptune:8010/v1","concurrency":1,"models":[]}],"worker_provider":"1","worker_model":"m1","utility_provider":"1","utility_model":"m1"}`,
		`{"keyboard_shortcuts":{"create_task":"control+k","create_task_submit":"meta+enter"}}`)

	var got struct {
		KeyboardShortcuts *struct {
			CreateTask       *string `json:"create_task"`
			CreateTaskSubmit *string `json:"create_task_submit"`
			StartTask        *string `json:"start_task"`
		} `json:"keyboard_shortcuts"`
		WorkerProvider string `json:"worker_provider"`
	}
	body := configBody(t, configServer(t, cs), http.MethodGet, "")
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode get config: %v", err)
	}

	if got.KeyboardShortcuts == nil {
		t.Fatalf("keyboard_shortcuts missing from the response: %s", body)
	}
	requireBinding(t, "create_task", &types.KeyboardShortcuts{CreateTask: got.KeyboardShortcuts.CreateTask}, new("control+k"))
	requireBinding(t, "create_task_submit", &types.KeyboardShortcuts{CreateTaskSubmit: got.KeyboardShortcuts.CreateTaskSubmit}, new("meta+enter"))
	requireBinding(t, "start_task", &types.KeyboardShortcuts{StartTask: got.KeyboardShortcuts.StartTask}, nil)
	if strings.Contains(string(body), `"start_task"`) {
		t.Errorf("unset binding must be omitted from the object, not sent as null: %s", body)
	}
	if got.WorkerProvider != "1" {
		t.Errorf("worker_provider = %q after a shortcuts-only PUT, want \"1\" (partial update must not clobber)", got.WorkerProvider)
	}
}

func TestHandleConfig_KeyboardShortcutsResetOmittedInResponse(t *testing.T) {
	cs := testConfigStore(t)

	// An empty struct is a reset: the response must omit the field so a client reads "all defaults"
	// rather than a half-set binding.
	body := configBody(t, configServer(t, cs), http.MethodPut, `{"keyboard_shortcuts":{}}`)
	var got map[string]jsontext.Value
	if err := json.UnmarshalRead(bytes.NewReader(body), &got); err != nil {
		t.Fatalf("decode PUT response: %v", err)
	}
	if _, ok := got["keyboard_shortcuts"]; ok {
		t.Fatalf("expected keyboard_shortcuts omitted from PUT response after reset")
	}
}
