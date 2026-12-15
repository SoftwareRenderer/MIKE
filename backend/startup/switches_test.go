package startup

import (
	"os"
	"strings"
	"testing"
)

// The opt-in switches are the exact value "1" and nothing else: a truthy-looking typo is not the
// opt-in it was meant to be, and the operator hears about it instead of being refused later.
func TestOptInSwitchesAreTheExactValueOne(t *testing.T) {
	cases := []struct {
		value string
		want  bool
	}{
		{value: "1", want: true},
		{value: "", want: false},  // set-but-empty means unset
		{value: "0", want: false}, // the explicit no
		{value: "true", want: false},
		{value: "yes", want: false},
		{value: "on", want: false},
		{value: " 1 ", want: false}, // not trimmed: the value is the literal, not a sentence
	}
	for _, tc := range cases {
		for _, name := range []string{EnvAllowRootFS, EnvDangerZone, EnvTrustProxy, EnvGCDryRun, EnvPProf, EnvRestrictMCP, EnvRestrictStatReset, EnvAllowPairingLogin} {
			t.Run(name+"="+tc.value, func(t *testing.T) {
				t.Setenv(name, tc.value)
				c := mustResolve(t, Flags{})
				var got bool
				switch name {
				case EnvAllowRootFS:
					got = c.AllowRootFS
				case EnvDangerZone:
					got = c.DangerZone
				case EnvTrustProxy:
					got = c.TrustProxy
				case EnvGCDryRun:
					got = c.GCDryRun
				case EnvPProf:
					got = c.PProf
				case EnvRestrictMCP:
					got = c.RestrictMCP
				case EnvRestrictStatReset:
					got = c.RestrictStatReset
				case EnvAllowPairingLogin:
					got = c.AllowPairingLogin
				}
				if got != tc.want {
					t.Errorf("%s=%q resolved to %v, want %v", name, tc.value, got, tc.want)
				}
				// A value that is set but does nothing must say so; the ordinary no ("", "0") must not.
				warned := strings.Contains(strings.Join(c.Warnings, "\n"), name)
				if wantWarn := tc.value != "" && tc.value != "1"; warned != wantWarn {
					t.Errorf("%s=%q warned=%v, want %v (warnings: %v)", name, tc.value, warned, wantWarn, c.Warnings)
				}
			})
		}
	}
}

// --reset-passkeys has no environment spelling: a credential-destroying command a stale variable can
// select is one that runs at every restart.
func TestResetPasskeysIsFlagOnly(t *testing.T) {
	if c := mustResolve(t, Flags{ResetPasskeys: true}); !c.ResetPasskeys {
		t.Error("Flags.ResetPasskeys did not reach the resolved config")
	}
	if c := mustResolve(t, Flags{}); c.ResetPasskeys {
		t.Error("the default is a server, not a wipe")
	}
	for _, name := range resolverEnv {
		if strings.Contains(name, "PASSKEY") {
			t.Errorf("%s exists: --reset-passkeys is deliberately flag-only", name)
		}
	}
}

// The sandbox sweep switch is not the exact-value-1 rule: MIKE_SANDBOX_SKIP_STARTUP_CLEANUP suppresses
// the sweep for any non-empty value, because it only ever turns the destructive half off. A truthy typo
// therefore costs a stale container rather than a live sandbox, and no boot warning is owed for it.
func TestSandboxSweepIsSuppressedByAnyNonEmptyValue(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   string
		unset   bool
		wantNew bool
	}{
		{name: "(unset)", unset: true, wantNew: true}, // unset: the server sweeps, as it always has
		{name: "1", value: "1", wantNew: false},       // the documented suppression
		{name: "yes", value: "yes", wantNew: false},   // any non-empty value suppresses
		{name: "0", value: "0", wantNew: false},       // even a value that reads as "no" suppresses
		{name: "(empty)", value: "", wantNew: true},   // set-but-empty means unset, as everywhere here
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvEncryptionKey, "a-long-enough-test-key")
			if tc.unset {
				os.Unsetenv(EnvSkipSandboxSweep)
			} else {
				t.Setenv(EnvSkipSandboxSweep, tc.value)
			}
			c := mustResolve(t, Flags{})
			if c.SweepStaleContainersAtBoot != tc.wantNew {
				t.Errorf("SweepStaleContainersAtBoot = %v, want %v", c.SweepStaleContainersAtBoot, tc.wantNew)
			}
		})
	}
}

// TestDisableUpdatesIsTheExactValue covers a switch that disables on one exact value and says so about a
// value that only looks like one: the failure it prevents is a deployment believing itself switched off
// while it is not.
func TestDisableUpdatesIsTheExactValue(t *testing.T) {
	cases := []struct {
		value    string
		want     bool
		wantWarn bool
	}{
		{value: ""},
		{value: "0"},
		{value: "1", want: true},
		{value: "true", wantWarn: true},
		{value: "yes", wantWarn: true},
		{value: " 1 ", wantWarn: true},
		{value: "01", wantWarn: true},
	}
	for _, tc := range cases {
		t.Run("MIKE_DISABLE_UPDATES="+tc.value, func(t *testing.T) {
			clearResolverEnv(t)
			t.Setenv(EnvDisableUpdates, tc.value)
			c := mustResolve(t, Flags{})
			if c.DisableUpdates != tc.want {
				t.Errorf("DisableUpdates = %v, want %v", c.DisableUpdates, tc.want)
			}
			warned := strings.Contains(strings.Join(c.Warnings, "\n"), EnvDisableUpdates)
			if warned != tc.wantWarn {
				t.Errorf("warned=%v, want %v (warnings: %v)", warned, tc.wantWarn, c.Warnings)
			}
			if tc.want && warned {
				t.Errorf("the value that disabled also warned: %v", c.Warnings)
			}
		})
	}
}
