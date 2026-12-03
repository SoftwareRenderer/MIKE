package extensions

// The bundled language extensions live in the sibling MIKE-extensions checkout and their manifests are
// what every install has to survive: a declaration this package refuses is a registry entry nobody can
// install.

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func bundledManifests(t *testing.T) map[string]*ExtensionManifest {
	t.Helper()

	// This package sits three levels under the repo root (backend/extensions), so the sibling
	// registry checkout needs one more ".." than the repo root path.
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "MIKE-extensions", "lsp"))
	if err != nil {
		t.Fatalf("cannot resolve the MIKE-extensions path: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("MIKE-extensions is not checked out beside this repo (%s): %v", dir, err)
	}

	found := map[string]*ExtensionManifest{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name(), "manifest.json"))
		if err != nil {
			t.Errorf("%s: no readable manifest.json in the registry source: %v", e.Name(), err)
			continue
		}
		var m ExtensionManifest
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Errorf("%s: manifest.json does not parse: %v", e.Name(), err)
			continue
		}
		found[e.Name()] = &m
	}
	if len(found) == 0 {
		t.Fatalf("no extension manifests under %s", dir)
	}
	return found
}

func TestBundledLSPManifests_Validate(t *testing.T) {
	manifests := bundledManifests(t)

	withDependencyCache := 0
	for name, m := range manifests {
		if err := m.Capabilities.GetLSP().Validate(); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if sb := lspSandboxFromManifest(m); sb != nil && sb.Dependency != nil {
			withDependencyCache++
			// A declaration that names a path the server does not read is worse than none: the
			// person grants a host directory, it gets mounted, and the server still answers from
			// the image. The env name is the least that can be checked mechanically here.
			if sb.Dependency.Env == "" || sb.Dependency.ContainerPath == "" {
				t.Errorf("%s: declares dependency_cache with an empty field (%+v)", name, sb.Dependency)
			}
		}
	}

	// At least one bundled server uses the mechanism: with none, the schema has no real user and
	// this case proves nothing.
	if withDependencyCache == 0 {
		t.Error("no bundled extension declares a dependency_cache — the mechanism has no real user")
	}
}

// TestBundledLSPManifests_CanActuallyFail: a health check must be able to fail. A command whose own
// flags tolerate the condition it reports (a `go list -e` that passes with an empty cache and with
// a full one) can never report anything, so it is not a gate.
func TestBundledLSPManifests_CanActuallyFail(t *testing.T) {
	for name, m := range bundledManifests(t) {
		sb := lspSandboxFromManifest(m)
		if sb == nil || sb.Environment == nil {
			continue
		}
		for _, arg := range sb.Environment.Check.Args {
			if strings.Contains(arg, "go list") && strings.Contains(arg, " -e ") {
				t.Errorf("%s: its environment check tolerates the very failure it is asked about (`go list -e` exits 0 on a package graph it could not load), so it can never report unhealthy: %q", name, arg)
			}
		}
	}
}

func TestBundledLSPManifests_GateIsActionable(t *testing.T) {
	for name, m := range bundledManifests(t) {
		sb := lspSandboxFromManifest(m)
		if sb == nil || sb.Environment == nil {
			continue
		}
		// The note is the whole user-facing half of the gate: suppressed noise plus no sentence is
		// indistinguishable from "the server found nothing".
		if sb.Environment.Note == "" {
			t.Errorf("%s: declares an environment gate with no note — the user gets silence where the answer is \"fix your project\"", name)
		}
		// A check is a fact the server itself can answer. A command that reaches the network would
		// always fail: the extension sandbox has none.
		for _, a := range append([]string{sb.Environment.Check.Command}, sb.Environment.Check.Args...) {
			if strings.HasPrefix(a, "http://") || strings.HasPrefix(a, "https://") {
				t.Errorf("%s: environment.check contacts a URL from a sandbox with no network: %q", name, a)
			}
		}
	}
}

// TestBundledLSPManifests_DeclareWhatTheGrammarEngineNeeds: `pairs` are what folding, bracket
// matching and bracket pair colorization are built from, and the two name fields write down a
// language's naming convention instead of assuming it.
//
// A profile missing them still highlights, because the engine's defaults cover it. A bundled manifest
// is what every install gets, and a convention nobody wrote down is a convention nobody can turn off.
func TestBundledLSPManifests_DeclareWhatTheGrammarEngineNeeds(t *testing.T) {
	declared := 0
	for name, m := range bundledManifests(t) {
		for profile, spec := range m.Capabilities.GetLSP().Syntax {
			where := fmt.Sprintf("%s: capabilities.lsp.syntax.%s", name, profile)
			declared++
			if len(spec.Pairs) == 0 {
				t.Errorf("%s declares no pairs — nothing to fold, match or color in a language with brackets", where)
			}
			if spec.CapitalizedTypes == nil {
				t.Errorf("%s leaves capitalized_types undeclared — an upper-case name is a type in this language because the engine guessed, not because the extension said so", where)
			}
			if spec.CallAsFunction == nil {
				t.Errorf("%s leaves call_as_function undeclared — a name applied to arguments is a function, and an author who disagrees needs a field to say it in", where)
			}
		}
	}
	if declared == 0 {
		t.Error("no bundled extension declares a syntax profile — the grammar engine has no real user")
	}
}
