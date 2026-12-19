// Package llmadapter adapts MIKE's OpenAI-compatible LLM request to the format a provider expects. A
// mapping is data, which an `llm`-type extension usually ships in a mappings file, and is selected by the
// provider base URL's prefix.
package llmadapter

import (
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// The template variables available to a header value and to a set-rule value.
const (
	varReasoningEffort = "reasoning_effort"
	varModel           = "model"
)

// Mapping describes how to adapt MIKE's request for one provider.
type Mapping struct {
	// Match is a provider base-URL prefix. A base matches when it equals the prefix or continues it with
	// a '/': "https://openrouter" does not match "https://openrouter.ai".
	Match string `json:"match"`
	// Headers to add after template resolution; one whose value still holds a {{placeholder}} is skipped.
	Headers map[string]string `json:"headers,omitempty"`
	// Body rewrites the request body in place.
	Body BodyRules `json:"body"`
}

// BodyRules describes request-body transformations, applied in the order remove, remove_if, set.
type BodyRules struct {
	Remove []string `json:"remove,omitempty"`
	// RemoveIf deletes a key when the key it names is absent: it drops tool_choice when no tools are sent.
	RemoveIf map[string]string  `json:"remove_if,omitempty"`
	Set      map[string]SetRule `json:"set,omitempty"`
}

// UnmarshalJSON accepts a set entry either as a plain-string shorthand (SetRule{Value: s}) or as a
// full SetRule object.
func (b *BodyRules) UnmarshalJSON(data []byte) error {
	var raw struct {
		Remove   []string          `json:"remove"`
		RemoveIf map[string]string `json:"remove_if"`
		Set      map[string]any    `json:"set"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	b.Remove = raw.Remove
	b.RemoveIf = raw.RemoveIf
	set := make(map[string]SetRule, len(raw.Set))
	for path, v := range raw.Set {
		switch tv := v.(type) {
		case string:
			set[path] = SetRule{Value: tv}
		case map[string]any:
			enc, err := json.Marshal(tv)
			if err != nil {
				return err
			}
			var rule SetRule
			if err := json.Unmarshal(enc, &rule); err != nil {
				return fmt.Errorf("set rule %q: %w", path, err)
			}
			set[path] = rule
		default:
			return fmt.Errorf("set rule %q: must be a string or object", path)
		}
	}
	b.Set = set
	return nil
}

// SetRule describes how to set one JSON body path.
type SetRule struct {
	// Variable used for gating and for a table lookup; when empty, the first placeholder names it.
	From string `json:"from,omitempty"`
	// Value to write: a template-resolved string, a scalar verbatim, or a lookup table with a '*' fallback.
	Value any `json:"value,omitzero"`
	// The rule applies only when the resolved From value is in this list. A gated rule with no
	// resolvable variable never applies.
	When []string `json:"when,omitempty"`
}

// Adapter holds the mapping set and answers which mapping one provider URL matches. The set is replaced
// as a whole, so a read never sees half of an update.
type Adapter struct {
	mu       sync.RWMutex
	mappings []Mapping
}

// NewAdapter returns an adapter that matches nothing until a mapping set is installed.
func NewAdapter() *Adapter { return &Adapter{} }

// SetMappings replaces the active mapping set. The first match wins.
func (a *Adapter) SetMappings(mappings []Mapping) {
	a.mu.Lock()
	a.mappings = mappings
	a.mu.Unlock()
}

// Adapt applies the first matching mapping to body and returns headers to add.
func (a *Adapter) Adapt(baseURL, model, effort string, body map[string]any) (headers map[string]string, match string, ok bool) {
	a.mu.RLock()
	m := a.match(baseURL)
	a.mu.RUnlock()
	if m == nil {
		return nil, "", false
	}
	vars := map[string]string{varReasoningEffort: effort, varModel: model}
	applyBody(m.Body, body, vars)
	return a.headers(m, vars), m.Match, true
}

// Headers returns the headers the mapping matching baseURL adds, and the match it was chosen by, without
// touching the request body.
func (a *Adapter) Headers(baseURL, model, effort string) (headers map[string]string, match string, ok bool) {
	a.mu.RLock()
	m := a.match(baseURL)
	a.mu.RUnlock()
	if m == nil {
		return nil, "", false
	}
	return a.headers(m, map[string]string{varReasoningEffort: effort, varModel: model}), m.Match, true
}

// headers resolves one mapping's header templates.
func (a *Adapter) headers(m *Mapping, vars map[string]string) map[string]string {
	headers := make(map[string]string, len(m.Headers))
	for k, tpl := range m.Headers {
		v := resolveTemplate(tpl, vars)
		if v == "" || strings.Contains(v, "{{") {
			// An empty value or an unresolved template is not sent: a provider would read
			// {{model}} as a literal value.
			continue
		}
		headers[k] = v
	}
	return headers
}

func (a *Adapter) match(baseURL string) *Mapping {
	base := strings.TrimRight(baseURL, "/")
	for i := range a.mappings {
		m := &a.mappings[i]
		if matchPrefix(base, m.Match) {
			return m
		}
	}
	return nil
}

func matchPrefix(base, prefix string) bool {
	prefix = strings.TrimRight(prefix, "/")
	if prefix == "" || base == "" {
		return false
	}
	if base == prefix {
		return true
	}
	return strings.HasPrefix(base, prefix+"/")
}

// MappingsFromJSON decodes the JSON of a mappings file into a mapping set.
func MappingsFromJSON(data []byte) ([]Mapping, error) {
	var ms []Mapping
	if err := json.Unmarshal(data, &ms); err != nil {
		return nil, err
	}
	return ms, nil
}

func applyBody(rules BodyRules, body map[string]any, vars map[string]string) {
	for _, p := range rules.Remove {
		deletePath(body, splitPath(p))
	}
	for key, absentKey := range rules.RemoveIf {
		if _, ok := body[absentKey]; !ok {
			delete(body, key)
		}
	}
	// Sorted order puts a shallow path before a deeper one, so a set on a parent path lands before,
	// and therefore cannot overwrite, a set on a child path.
	paths := make([]string, 0, len(rules.Set))
	for p := range rules.Set {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		val, ok := rules.Set[p].resolve(vars)
		if !ok {
			continue
		}
		setPath(body, splitPath(p), val)
	}
}

func (r SetRule) resolve(vars map[string]string) (any, bool) {
	table, isTable := r.Value.(map[string]any)
	if len(r.When) == 0 && !isTable {
		return resolvedValue(r.Value, vars)
	}
	from := r.From
	if from == "" {
		from = firstPlaceholder(r.placeholderString())
	}
	if isTable && from == "" {
		// A lookup table needs a variable to look up by, so the rule is skipped.
		return nil, false
	}
	if len(r.When) > 0 {
		if from == "" {
			return nil, false
		}
		v := vars[from]
		allowed := slices.Contains(r.When, v)
		if !allowed {
			return nil, false
		}
	}
	if isTable {
		v := vars[from]
		val, ok := table[v]
		if !ok {
			val, ok = table["*"]
		}
		if !ok {
			return nil, false
		}
		return resolvedValue(val, vars)
	}
	return resolvedValue(r.Value, vars)
}

func resolvedValue(val any, vars map[string]string) (any, bool) {
	switch tv := val.(type) {
	case string:
		res := resolveTemplate(tv, vars)
		if strings.Contains(res, "{{") {
			return nil, false
		}
		return res, true
	default:
		return tv, true
	}
}

func (r SetRule) placeholderString() string {
	s, _ := r.Value.(string)
	return s
}

func splitPath(p string) []string {
	p = strings.TrimSpace(p)
	if p == "" {
		return nil
	}
	return strings.Split(p, ".")
}

func setPath(body map[string]any, parts []string, val any) {
	if len(parts) == 0 {
		return
	}
	m := body
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[p] = next
		}
		m = next
	}
	m[parts[len(parts)-1]] = val
}

func deletePath(body map[string]any, parts []string) {
	if len(parts) == 0 {
		return
	}
	m := body
	for _, p := range parts[:len(parts)-1] {
		next, ok := m[p].(map[string]any)
		if !ok {
			return
		}
		m = next
	}
	delete(m, parts[len(parts)-1])
}

func firstPlaceholder(s string) string {
	i := strings.Index(s, "{{")
	if i < 0 {
		return ""
	}
	j := strings.Index(s[i:], "}}")
	if j < 0 {
		return ""
	}
	return strings.TrimSpace(s[i+2 : i+j])
}

// resolveTemplate replaces each {{var}} from vars. An unresolved placeholder is left intact.
func resolveTemplate(tpl string, vars map[string]string) string {
	for k, v := range vars {
		tpl = strings.ReplaceAll(tpl, "{{"+k+"}}", v)
	}
	return tpl
}
