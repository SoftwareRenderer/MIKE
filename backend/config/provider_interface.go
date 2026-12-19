package config

import (
	"fmt"

	"mike/backend/types"
)

// ProviderInterface returns the wire the provider matching a server URL speaks. An unknown URL answers the
// OpenAI-compatible one, which is what a client built for an endpoint this process cannot see must assume.
func (cs *ConfigStore) ProviderInterface(serverURL string) string {
	p := cs.ResolveProviderByURL(serverURL)
	if p == nil {
		return types.ProviderInterfaceOpenAI
	}
	return p.EffectiveInterface()
}

// ProbeInterface decides the wire one of the two probes dials: the value the Settings card states, or the
// stored row when the card names none — the card being tested is usually one that has not been saved yet.
func (cs *ConfigStore) ProbeInterface(serverURL, requested string) string {
	switch requested {
	case types.ProviderInterfaceOpenAI, types.ProviderInterfaceAnthropic:
		return requested
	}
	return cs.ProviderInterface(serverURL)
}

// validateProviderInterface refuses an interface that names no wire this build speaks. An empty value is not
// a refusal — a row built in Go carries none, and speaks the OpenAI-compatible one. A mistyped name is not
// clamped to the default either: read as `openai` it would send Messages-shaped bytes at a chat-completions
// endpoint, and the operator would read the provider's refusal as an outage.
func validateProviderInterface(providers []types.Provider) error {
	for _, p := range providers {
		switch p.EffectiveInterface() {
		case types.ProviderInterfaceOpenAI, types.ProviderInterfaceAnthropic:
		default:
			return fmt.Errorf("%w: %s: interface %q is neither %q nor %q",
				ErrInvalidConfig, providerRowLabel(p, ""), p.Interface,
				types.ProviderInterfaceOpenAI, types.ProviderInterfaceAnthropic)
		}
	}
	return nil
}
