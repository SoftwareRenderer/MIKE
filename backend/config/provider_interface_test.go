package config

import (
	"errors"
	"strings"
	"testing"

	"mike/backend/types"
)

// interfaceStore saves one LLM provider whose row names the given wire.
func interfaceStore(t *testing.T, iface string) (*ConfigStore, error) {
	t.Helper()
	cs := testConfigStore(t)
	return cs, cs.UpdateConfig(&types.Config{
		Providers: []types.Provider{{
			Kind:      types.ProviderKindLLM,
			Name:      "primary",
			URL:       "http://llm:8012/v1",
			Interface: iface,
			Models:    []types.ModelConfig{{Name: "model-a"}},
		}},
	})
}

// TestSaveRefusesANameThatIsNoWire: a value outside the two is refused naming the provider and the value,
// and the row it refused is left unstored — a name clamped to the default instead would send
// Messages-shaped bytes at a chat-completions endpoint and read back as a healthy provider.
func TestSaveRefusesANameThatIsNoWire(t *testing.T) {
	t.Parallel()
	for _, iface := range []string{"claude", "anthropic-messages", "OpenAI", " anthropic"} {
		cs, err := interfaceStore(t, iface)
		if err == nil {
			t.Errorf("interface %q was saved; only the two named wires may be stored", iface)
			continue
		}
		if !errors.Is(err, ErrInvalidConfig) {
			t.Errorf("interface %q refused with %v, want ErrInvalidConfig", iface, err)
		}
		if !strings.Contains(err.Error(), iface) || !strings.Contains(err.Error(), "primary") {
			t.Errorf("interface %q refused with %q, want the value and the provider named", iface, err)
		}
		if read, err := cs.Config(); err != nil || len(read.Providers) != 0 {
			t.Errorf("the refused save left %d provider row(s): %+v", len(read.Providers), read.Providers)
		}
	}
}

// TestSaveStoresEitherWire: both named wires round-trip, and an omitted one stores as the
// OpenAI-compatible wire rather than as nothing.
func TestSaveStoresEitherWire(t *testing.T) {
	t.Parallel()
	cases := []struct {
		stored string
		want   string
	}{
		{stored: "", want: types.ProviderInterfaceOpenAI},
		{stored: types.ProviderInterfaceOpenAI, want: types.ProviderInterfaceOpenAI},
		{stored: types.ProviderInterfaceAnthropic, want: types.ProviderInterfaceAnthropic},
	}
	for _, tc := range cases {
		cs, err := interfaceStore(t, tc.stored)
		if err != nil {
			t.Fatalf("save interface %q: %v", tc.stored, err)
		}
		if got := cs.ProviderInterface("http://llm:8012/v1"); got != tc.want {
			t.Errorf("ProviderInterface after storing %q = %q, want %q", tc.stored, got, tc.want)
		}
	}
}

// An endpoint no row names has no wire to read, so the client is built for the one every row carried
// before Messages existed.
func TestProviderInterfaceOfAnUnknownEndpoint(t *testing.T) {
	t.Parallel()
	cs, err := interfaceStore(t, types.ProviderInterfaceAnthropic)
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	if got := cs.ProviderInterface("http://elsewhere:9/v1"); got != types.ProviderInterfaceOpenAI {
		t.Errorf("ProviderInterface(unknown URL) = %q, want %q", got, types.ProviderInterfaceOpenAI)
	}
	// The trailing slash is not part of a provider's identity here either.
	if got := cs.ProviderInterface("http://llm:8012/v1/"); got != types.ProviderInterfaceAnthropic {
		t.Errorf("ProviderInterface(trailing-slash URL) = %q, want %q", got, types.ProviderInterfaceAnthropic)
	}
}

// The provider file passes the same screens a save does, so the same mistake stops the boot.
func TestLoadProviderFileRefusesANameThatIsNoWire(t *testing.T) {
	t.Parallel()
	msg := providerFileError(t, `[{"url":"http://localhost:8080/v1","models":["m"],"interface":"claude"}]`, nil)
	for _, want := range []string{"interface", "claude", "providers file"} {
		if !strings.Contains(msg, want) {
			t.Errorf("refusal %q does not name %q", msg, want)
		}
	}

	pf := loadProviderFileJSON(t, `[{"url":"http://localhost:8080/v1","models":["m"],"interface":"anthropic"}]`, nil)
	if got := pf.Providers()[0].EffectiveInterface(); got != types.ProviderInterfaceAnthropic {
		t.Errorf("file row reads %q, want %q", got, types.ProviderInterfaceAnthropic)
	}
}
