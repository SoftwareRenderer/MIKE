package config

import (
	"encoding/json/v2"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"mike/backend/types"
)

// preferenceFieldsByTag maps each JSON tag of types.Config to its field, and reports which of those
// fields a table entry can hold: a pointer to a scalar, whose nil is the answer "never asked".
// *OperatingMode counts (a defined string); *KeyboardShortcuts does not, though it has a row.
func preferenceFieldsByTag() (byTag map[string]reflect.StructField, preference map[string]bool) {
	byTag = map[string]reflect.StructField{}
	preference = map[string]bool{}
	cfg := reflect.TypeFor[types.Config]()
	for f := range cfg.Fields() {
		tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if tag == "" {
			continue
		}
		byTag[tag] = f
		if f.Type.Kind() != reflect.Pointer {
			continue
		}
		switch f.Type.Elem().Kind() {
		case reflect.Bool, reflect.Int, reflect.String:
			preference[tag] = true
		}
	}
	return byTag, preference
}

// sampleRow is one row each shape reads, and writes back byte for byte.
func sampleRow(p configPref) string {
	switch p.(type) {
	case stringPref:
		return "sample"
	case flagPref:
		return "true"
	case intPref:
		return "7"
	case modePref:
		return string(types.ModePlan)
	case shortcutsPref:
		return `{"start_task":"ctrl+t"}`
	}
	return ""
}

// TestPreferenceTableCoversEveryPreference is the completeness check a round-trip test cannot be.
// updates_test.go walks every preference through the handler, so a mistyped key already fails a test;
// what nothing could see is the preference with no table entry at all — a field added to types.Config and
// left out of the table reads as unset forever, saves nothing, and answers a PUT by dropping the key.
func TestPreferenceTableCoversEveryPreference(t *testing.T) {
	byTag, preference := preferenceFieldsByTag()

	seen := map[string]bool{}
	for _, p := range configPrefs {
		key := p.rowKey()
		if seen[key] {
			t.Errorf("two table entries store row %q", key)
			continue
		}
		seen[key] = true

		field, ok := byTag[key]
		if !ok {
			t.Errorf("table entry %q names no types.Config field by its JSON tag, so the row is stored "+
				"and never carried", key)
			continue
		}

		// decode then encode must move the field the key names and hand back the same row. An entry
		// whose closures came from a neighbour stores one field into two rows and reads the other one
		// back forever.
		raw := sampleRow(p)
		if raw == "" {
			t.Errorf("table entry %q has shape %T, which the test has no sample row for", key, p)
			continue
		}
		cfg := &types.Config{}
		p.decode(raw, cfg)
		if moved := reflect.ValueOf(cfg).Elem().FieldByName(field.Name); !fieldHoldsValue(moved) {
			t.Errorf("table entry %q did not set %s, so it reads or writes someone else's field", key, field.Name)
		}
		text, ok, err := p.encode(cfg)
		if err != nil || !ok || text != raw {
			t.Errorf("row %q: decode(%q) then encode gave (%q, %t, %v), want the row back unchanged",
				key, raw, text, ok, err)
		}
	}

	for tag := range preference {
		if !seen[tag] {
			t.Errorf("types.Config has preference %q, but configPrefs has no entry for it: it is never "+
				"read, never saved, and a PUT drops it", tag)
		}
	}
}

func fieldHoldsValue(v reflect.Value) bool {
	if !v.IsValid() {
		return false
	}
	switch v.Kind() {
	case reflect.Pointer:
		return !v.IsNil()
	case reflect.String:
		return v.String() != ""
	}
	return false
}

// TestEveryPreferenceMergesItsOwnKey covers the third consumer of the table: the PUT merge. Each entry
// must take its own key out of the body and leave the current value alone when the body never sent it.
// That is the partial-update contract read row by row, which no hand-written line states any more.
func TestEveryPreferenceMergesItsOwnKey(t *testing.T) {
	byTag, _ := preferenceFieldsByTag()
	for _, p := range configPrefs {
		key, body := p.rowKey(), sampleBody(p)
		if body == "" {
			t.Errorf("table entry %q has shape %T, which the test has no body value for", key, p)
			continue
		}
		field := byTag[key]

		updates, err := newConfigUpdates([]byte(`{"` + key + `":` + body + `}`))
		if err != nil {
			t.Fatalf("build a body for %q: %v", key, err)
		}
		cfg := &types.Config{}
		p.merge(updates, cfg)
		if updates.err != nil {
			t.Errorf("row %q: merging the value this endpoint sends was recorded as a bad field: %v", key, updates.err)
		}
		if sent := reflect.ValueOf(cfg).Elem().FieldByName(field.Name); !fieldHoldsValue(sent) {
			t.Errorf("row %q: PUT %q did not set %s", key, body, field.Name)
		}

		// A body that never mentions the key keeps the answer the config holds — a stored false must not
		// come back as no opinion, and an unanswered row must not be written as one.
		kept := &types.Config{}
		p.merge(updates, kept)
		before := reflect.ValueOf(kept).Elem().FieldByName(field.Name).Interface()
		absent, err := newConfigUpdates([]byte(`{}`))
		if err != nil {
			t.Fatalf("build an empty body: %v", err)
		}
		p.merge(absent, kept)
		after := reflect.ValueOf(kept).Elem().FieldByName(field.Name).Interface()
		if !reflect.DeepEqual(before, after) {
			t.Errorf("row %q: a body holding nothing changed %s from %v to %v", key, field.Name, before, after)
		}
	}
}

// sampleBody is the JSON value a PUT sends for each shape, beside sampleRow's stored form of it.
func sampleBody(p configPref) string {
	switch p.(type) {
	case stringPref:
		return `"sample"`
	case flagPref:
		return `true`
	case intPref:
		return `7`
	case modePref:
		return `"plan"`
	case shortcutsPref:
		return `{"start_task":"ctrl+t"}`
	}
	return ""
}

// TestConfigRowKeysComeFromTheTable says the read list is the table's key list, so a full read cannot
// fetch a row the write ladder does not write, or miss one it does.
func TestConfigRowKeysComeFromTheTable(t *testing.T) {
	if len(configRowKeys) != len(configPrefs) {
		t.Fatalf("configRowKeys holds %d rows, the table has %d entries", len(configRowKeys), len(configPrefs))
	}
	inTable := map[string]bool{}
	for _, p := range configPrefs {
		inTable[p.rowKey()] = true
	}
	for _, key := range configRowKeys {
		if !inTable[key] {
			t.Errorf("configRowKeys reads row %q, which no table entry owns", key)
		}
		delete(inTable, key)
	}
	for key := range inTable {
		t.Errorf("table entry %q is absent from configRowKeys, so a full read never fetches its row", key)
	}
}

// TestAutoSummarizeThreshold reads the one Settings value both summarization triggers share: unset is
// the compiled-in default, a stored value is sent as stored, and a stored value outside the range reads
// as unset — which is why the PUT clamps rather than refusing, keeping what the UI displays equal to what
// gets stored.
func TestAutoSummarizeThreshold(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store *int
		want  int
	}{
		{name: "unset is the default", want: 90},
		{name: "a stored value is sent as stored", store: new(60), want: 60},
		{name: "a stored value outside the range reads as unset", store: new(0), want: 90},
		{name: "a stored value above the range reads as unset", store: new(101), want: 90},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cs := testConfigStore(t)
			if tc.store != nil {
				cfg, err := cs.GetConfig()
				if err != nil {
					t.Fatalf("get config: %v", err)
				}
				cfg.DefaultAutoSummarizeThreshold = tc.store
				if err := cs.UpdateConfig(cfg); err != nil {
					t.Fatalf("update config: %v", err)
				}
			}
			if got := cs.AutoSummarizeThreshold(); got != tc.want {
				t.Fatalf("AutoSummarizeThreshold() = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestUIFlagPreferences covers every *bool preference in the config in one place, because they share one
// storage rule and its three failure modes:
//
//   - unset must stay nil, so /api/config OMITS the key and the client default applies;
//   - true must round-trip;
//   - an explicit false must come back PRESENT: collapsing it to nil would restore the behaviour the
//     person switched off.
func TestUIFlagPreferences(t *testing.T) {
	flags := []struct {
		name string
		set  func(cfg *types.Config, v *bool)
		get  func(cfg *types.Config) *bool
		// accessor is the read path some preferences expose; nil when there is none.
		accessor func(cs *ConfigStore) bool
		// unset is the answer that accessor owes while the row is absent: off, unless the preference is on
		// by default.
		unset bool
	}{
		{
			name: "hide_model_badge",
			set:  func(c *types.Config, v *bool) { c.HideModelBadge = v },
			get:  func(c *types.Config) *bool { return c.HideModelBadge },
		},
		{
			name:     "run_siblings_parallel",
			set:      func(c *types.Config, v *bool) { c.RunSiblingsParallel = v },
			get:      func(c *types.Config) *bool { return c.RunSiblingsParallel },
			accessor: func(cs *ConfigStore) bool { return cs.GetRunSiblingsParallel() },
		},
		{
			name: "sort_oldest_first",
			set:  func(c *types.Config, v *bool) { c.SortOldestFirst = v },
			get:  func(c *types.Config) *bool { return c.SortOldestFirst },
		},
		{
			// The client default is ON, so a stored false is the only thing that turns it off.
			name: "auto_maximize_chat_mobile",
			set:  func(c *types.Config, v *bool) { c.AutoMaximizeChatMobile = v },
			get:  func(c *types.Config) *bool { return c.AutoMaximizeChatMobile },
		},
		{
			// Reasoning stays off the wire until a person asks for the streamed text.
			name:     "collapse_reasoning",
			set:      func(c *types.Config, v *bool) { c.CollapseReasoning = v },
			get:      func(c *types.Config) *bool { return c.CollapseReasoning },
			accessor: func(cs *ConfigStore) bool { return cs.GetCollapseReasoning() },
			unset:    true,
		},
		{
			// The chat folds a turn's tool work until a person asks for every row.
			name: "focus_on_messages",
			set:  func(c *types.Config, v *bool) { c.FocusOnMessages = v },
			get:  func(c *types.Config) *bool { return c.FocusOnMessages },
		},
		{
			// Off until a person turns it on.
			name:     "reclaim_idle_sandbox",
			set:      func(c *types.Config, v *bool) { c.ReclaimIdleSandbox = v },
			get:      func(c *types.Config) *bool { return c.ReclaimIdleSandbox },
			accessor: func(cs *ConfigStore) bool { return cs.GetReclaimIdleSandbox() },
		},
		{
			// A run that hit its failed-turn limit is handed back until this is on.
			name:     "loop_breaker",
			set:      func(c *types.Config, v *bool) { c.LoopBreaker = v },
			get:      func(c *types.Config) *bool { return c.LoopBreaker },
			accessor: func(cs *ConfigStore) bool { return cs.GetLoopBreaker() },
		},
		{
			// A run keeps its provider's slot until this is on.
			name:     "unpin_llm_slots",
			set:      func(c *types.Config, v *bool) { c.UnpinLLMSlots = v },
			get:      func(c *types.Config) *bool { return c.UnpinLLMSlots },
			accessor: func(cs *ConfigStore) bool { return cs.GetUnpinLLMSlots() },
		},
		{
			// Unset is "never asked", not "off": a stored answer must not dissolve back into
			// never-asked, and only the round-trip rows tell them apart.
			name: "update_check_enabled",
			set:  func(c *types.Config, v *bool) { c.UpdateCheckEnabled = v },
			get:  func(c *types.Config) *bool { return c.UpdateCheckEnabled },
		},
	}

	for _, f := range flags {
		t.Run(f.name+" is unset and omitted from the response", func(t *testing.T) {
			cs := testConfigStore(t)
			cfg, err := cs.GetConfig()
			if err != nil {
				t.Fatalf("get config: %v", err)
			}
			if got := f.get(cfg); got != nil {
				t.Fatalf("expected nil %s when unset, got %v", f.name, *got)
			}
			b, err := json.Marshal(cs.buildConfigResponse(cfg))
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			// Match the JSON key, not the bare name: the temp database path in this very
			// response contains the subtest name, which mentions the key.
			if strings.Contains(string(b), `"`+f.name+`":`) {
				t.Fatalf("expected %q omitted from the response when nil, got %s", f.name, b)
			}
			if f.accessor != nil {
				if got := f.accessor(cs); got != f.unset {
					t.Errorf("accessor = %t while %s is unset, want %t", got, f.name, f.unset)
				}
			}
		})

		t.Run(f.name+" round-trips true and an explicit false", func(t *testing.T) {
			cs := testConfigStore(t)
			// true → false → true also proves an explicit value overwrites the previous one.
			for _, want := range []bool{true, false, true} {
				cfg, err := cs.GetConfig()
				if err != nil {
					t.Fatalf("get config: %v", err)
				}
				f.set(cfg, new(want))
				if err := cs.UpdateConfig(cfg); err != nil {
					t.Fatalf("update config: %v", err)
				}

				read, err := cs.GetConfig()
				if err != nil {
					t.Fatalf("get config: %v", err)
				}
				got := f.get(read)
				if got == nil {
					t.Fatalf("%s=%t came back as nil (unset) — it must stay present", f.name, want)
				}
				if *got != want {
					t.Fatalf("%s = %t, want %t", f.name, *got, want)
				}

				b, err := json.Marshal(cs.buildConfigResponse(read))
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				if wantJSON := `"` + f.name + `":` + strconv.FormatBool(want); !strings.Contains(string(b), wantJSON) {
					t.Fatalf("expected %s in the response, got %s", wantJSON, b)
				}
				if f.accessor != nil && f.accessor(cs) != want {
					t.Errorf("accessor = %t, want %t for %s", f.accessor(cs), want, f.name)
				}
			}
		})
	}
}
