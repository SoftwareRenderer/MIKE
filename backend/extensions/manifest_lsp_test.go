package extensions

import (
	"encoding/json/v2"
	"strings"
	"testing"
)

// TestSyntaxSpecValidateRealWorldShapes covers the two shapes the JavaScript fixture cannot
// exercise: a repeated-character quote (Python's triple quote) and a second line-comment marker.
func TestSyntaxSpecValidateRealWorldShapes(t *testing.T) {
	python := SyntaxSpec{
		LineComment: "#",
		Strings: []StringToken{
			{Quote: "\"\"\"", Escapes: true, Multiline: true},
			{Quote: "'''", Escapes: true, Multiline: true},
			{Quote: "\"", Escapes: true},
			{Quote: "'", Escapes: true},
		},
		Pairs:    []CommentToken{{Open: "{", Close: "}"}, {Open: "(", Close: ")"}, {Open: "[", Close: "]"}},
		Keywords: []string{"def", "class", "return", "import", "from", "with", "as", "yield"},
		Types:    []string{"int", "str", "bool", "bytes", "float"},
		Numbers:  true,
	}
	if err := python.Validate(); err != nil {
		t.Errorf("Python-shaped profile rejected: %v", err)
	}

	php := SyntaxSpec{
		LineComment:  "//",
		LineComments: []string{"#"},
		BlockComment: &CommentToken{Open: "/*", Close: "*/"},
		Strings:      []StringToken{{Quote: "\""}, {Quote: "'"}},
		Pairs:        []CommentToken{{Open: "{", Close: "}"}, {Open: "(", Close: ")"}},
		Keywords:     []string{"function", "class", "public", "static", "echo", "return"},
		Numbers:      true,
	}
	if err := php.Validate(); err != nil {
		t.Errorf("PHP-shaped profile rejected: %v", err)
	}

	if err := (SyntaxSpec{Strings: []StringToken{{Quote: "`"}, {Quote: "`"}}}).Validate(); err == nil ||
		!strings.Contains(err.Error(), "declared twice") {
		t.Errorf("duplicate quote accepted: %v", err)
	}
}

func TestLSPConfigValidate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*LSPConfig)
		wantErr string
	}{
		{name: "a declared manifest is valid", wantErr: ""},
		{
			name:    "no file type declared",
			mutate:  func(c *LSPConfig) { c.FileTypes = nil },
			wantErr: "at least one file type",
		},
		{
			name:    "leading dot",
			mutate:  func(c *LSPConfig) { c.FileTypes[0].Extension = ".ts" },
			wantErr: "must not start with a dot",
		},
		{
			name:    "uppercase extension never matches",
			mutate:  func(c *LSPConfig) { c.FileTypes[0].Extension = "TS" },
			wantErr: "must be lowercase",
		},
		{
			name:    "path in the extension",
			mutate:  func(c *LSPConfig) { c.FileTypes[0].Extension = "a/b" },
			wantErr: "bare suffix",
		},
		{
			name: "same extension twice",
			mutate: func(c *LSPConfig) {
				c.FileTypes = append(c.FileTypes, LSPFileType{Extension: "ts", LanguageID: "typescript"})
			},
			wantErr: "declared twice",
		},
		{
			name:    "languageId missing",
			mutate:  func(c *LSPConfig) { c.FileTypes[1].LanguageID = "" },
			wantErr: "language_id is empty",
		},
		{
			name:    "languageId capitalized is not a well-known id",
			mutate:  func(c *LSPConfig) { c.FileTypes[0].LanguageID = "TypeScript" },
			wantErr: "language_id \"TypeScript\" must be lowercase",
		},
		{
			name:    "syntax profile that does not exist",
			mutate:  func(c *LSPConfig) { c.FileTypes[0].Syntax = "typescript-ish" },
			wantErr: "names no profile",
		},
		{
			name:    "profile that tokenizes nothing",
			mutate:  func(c *LSPConfig) { c.Syntax["empty"] = SyntaxSpec{}; c.FileTypes[0].Syntax = "empty" },
			wantErr: "declares nothing to tokenize",
		},
		{
			// Both shape rules off with nothing else declared gives a grammar that styles
			// nothing; the validation refuses it.
			name: "profile that only refuses the shape rules",
			mutate: func(c *LSPConfig) {
				off := false
				c.Syntax["ts"] = SyntaxSpec{CapitalizedTypes: &off, CallAsFunction: &off}
			},
			wantErr: "declares nothing to tokenize",
		},
		{
			name:    "shape rule asked for on its own",
			mutate:  func(c *LSPConfig) { on := true; c.Syntax["ts"] = SyntaxSpec{CallAsFunction: &on} },
			wantErr: "",
		},
		{
			name:    "block comment with no closer",
			mutate:  func(c *LSPConfig) { c.Syntax["ts"] = SyntaxSpec{BlockComment: &CommentToken{Open: "/*"}} },
			wantErr: "needs both open and close",
		},
		{
			// A quote is one character or that character repeated (Python's triple quote); a
			// multi-character sequence is a delimiter, not a quote.
			name:    "string quote must be one character repeated",
			mutate:  func(c *LSPConfig) { c.Syntax["ts"] = SyntaxSpec{Strings: []StringToken{{Quote: "<|"}}} },
			wantErr: "one character repeated",
		},
		{
			name: "line comment marker declared twice",
			mutate: func(c *LSPConfig) {
				spec := c.Syntax["ts"]
				spec.LineComments = []string{"//"}
				c.Syntax["ts"] = spec
			},
			wantErr: "repeats line_comment",
		},
		{
			name:    "bracket pair longer than one character cannot be folded",
			mutate:  func(c *LSPConfig) { c.Syntax["ts"] = SyntaxSpec{Pairs: []CommentToken{{Open: "<%", Close: "%>"}}} },
			wantErr: "single characters",
		},
		{
			name:    "bracket pair whose halves are identical",
			mutate:  func(c *LSPConfig) { c.Syntax["ts"] = SyntaxSpec{Pairs: []CommentToken{{Open: "|", Close: "|"}}} },
			wantErr: "identical",
		},
		{
			name:    "keyword containing a space never matches",
			mutate:  func(c *LSPConfig) { c.Syntax["ts"] = SyntaxSpec{Keywords: []string{"export default"}} },
			wantErr: "must be a single word",
		},
		{
			name: "region marker missing its end",
			mutate: func(c *LSPConfig) {
				spec := c.Syntax["ts"]
				spec.Region = &CommentToken{Open: "#region"}
				c.Syntax["ts"] = spec
			},
			wantErr: "region needs both",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tsConfig()
			if tt.mutate != nil {
				tt.mutate(cfg)
			}
			err := cfg.Validate()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want no error", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate() = nil, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Validate() = %q, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

// TestSyntaxSpecNameRulesRoundTrip holds the pair's shape: the browser reads a missing key as the
// default (true), so an author's explicit false survives decoding, storage and re-encoding. A plain
// bool with omitempty drops it, and the refusal reaches the browser as a request.
func TestSyntaxSpecNameRulesRoundTrip(t *testing.T) {
	yes, no := true, false

	for _, tt := range []struct {
		name string
		json string
		want *bool
	}{
		{"absent stays absent", `{"keywords":["go"]}`, nil},
		{"false stays false", `{"keywords":["go"],"capitalized_types":false}`, &no},
		{"true stays true", `{"keywords":["go"],"capitalized_types":true}`, &yes},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var spec SyntaxSpec
			if err := json.Unmarshal([]byte(tt.json), &spec); err != nil {
				t.Fatalf("decode the manifest: %v", err)
			}
			out, err := json.Marshal(spec)
			if err != nil {
				t.Fatalf("encode it back for the browser: %v", err)
			}
			var again SyntaxSpec
			if err := json.Unmarshal(out, &again); err != nil {
				t.Fatalf("decode what the browser got: %v (%s)", err, out)
			}

			switch {
			case tt.want == nil && again.CapitalizedTypes != nil:
				t.Errorf("CapitalizedTypes = %v after the round trip, want the key absent (%s)", *again.CapitalizedTypes, out)
			case tt.want != nil && again.CapitalizedTypes == nil:
				t.Errorf("CapitalizedTypes came back absent, want %v — absent reads as the default true in the browser (%s)", *tt.want, out)
			case tt.want != nil && *again.CapitalizedTypes != *tt.want:
				t.Errorf("CapitalizedTypes = %v, want %v (%s)", *again.CapitalizedTypes, *tt.want, out)
			}
		})
	}

	// The two fields are independent: turning one off must not silently turn the other off too.
	var spec SyntaxSpec
	if err := json.Unmarshal([]byte(`{"keywords":["go"],"call_as_function":false}`), &spec); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if spec.CallAsFunction == nil || *spec.CallAsFunction {
		t.Errorf("CallAsFunction = %v, want an explicit false", spec.CallAsFunction)
	}
	if spec.CapitalizedTypes != nil {
		t.Errorf("CapitalizedTypes = %v, want it untouched by the other field's refusal", *spec.CapitalizedTypes)
	}
}
