package startup

import (
	"os"
	"strings"
	"testing"
)

// A missing encryption key is a refusal at resolution, before any side effect (data directory, trace
// file, TLS material) has happened, so a refused boot leaves nothing behind.
func TestResolveRefusesAMissingEncryptionKey(t *testing.T) {
	t.Setenv(EnvEncryptionKey, "")
	os.Unsetenv(EnvEncryptionKey)
	if _, err := Resolve(Flags{}); err == nil {
		t.Fatal("Resolve accepted a process with no encryption key")
	} else if !strings.Contains(err.Error(), EnvEncryptionKey) {
		t.Errorf("error %q must name the variable", err)
	}
}

// TestResolveRefusesAnUnparsableListenAddress covers Resolve refusing a listen address that resolves to
// nothing and naming the variable, instead of leaving a later net.Listen failure to say only "too many
// colons".
func TestResolveRefusesAnUnparsableListenAddress(t *testing.T) {
	t.Setenv(EnvEncryptionKey, "a-long-enough-test-key")
	t.Setenv(EnvListen, ":nope:")
	c, err := Resolve(Flags{})
	if err == nil {
		t.Fatalf("Resolve accepted listen address %q and produced %q", ":nope:", c.Addr)
	}
	if !strings.Contains(err.Error(), EnvListen) {
		t.Errorf("error %q must name %s", err, EnvListen)
	}
}

func TestResolveRefusesHalfACertificatePair(t *testing.T) {
	cases := []struct {
		name  string
		env   map[string]string
		flags Flags
	}{
		{name: "--tls-cert alone", flags: Flags{TLSCertPath: "/srv/mike.crt"}},
		{name: "--tls-key alone", flags: Flags{TLSKeyPath: "/srv/mike.key"}},
		{name: EnvTLSCert + " alone", env: map[string]string{EnvTLSCert: "/srv/mike.crt"}},
		{name: EnvTLSKey + " alone", env: map[string]string{EnvTLSKey: "/srv/mike.key"}},
		{name: "a flag's cert with " + EnvTLSKey + " set empty, which is how compose spells an unset value", env: map[string]string{EnvTLSKey: ""}, flags: Flags{TLSCertPath: "/srv/mike.crt"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearResolverEnv(t)
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			_, err := resolveWithKey(t, tc.flags)
			if err == nil {
				t.Fatalf("Resolve accepted half a certificate pair: %+v %v", tc.env, tc.flags)
			}
			for _, want := range []string{"--tls-cert", "--tls-key", EnvTLSCert, EnvTLSKey} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not name %s", err, want)
				}
			}
		})
	}
}

// The login budget cannot be turned off by a typo: 0, negative and unparsable values fall back to the
// default and report it.
func TestLoginRateLimitCannotBeDisabled(t *testing.T) {
	for _, raw := range []string{"0", "-3", "five", "5.5", ""} {
		t.Run("MIKE_LOGIN_RATE_LIMIT="+raw, func(t *testing.T) {
			if raw == "" {
				t.Setenv(EnvLoginRateLimit, "")
				os.Unsetenv(EnvLoginRateLimit)
			} else {
				t.Setenv(EnvLoginRateLimit, raw)
			}
			c := mustResolve(t, Flags{})
			if c.LoginRateLimit != DefaultLoginRateLimit {
				t.Errorf("limit = %d, want the default %d", c.LoginRateLimit, DefaultLoginRateLimit)
			}
			if raw != "" {
				if !strings.Contains(strings.Join(c.Warnings, "\n"), EnvLoginRateLimit) {
					t.Errorf("a value that fell back must be reported, got warnings %v", c.Warnings)
				}
			} else if len(c.Warnings) != 0 {
				t.Errorf("an unset budget is the ordinary case and warns about nothing, got %v", c.Warnings)
			}
		})
	}
	t.Run("a positive budget is honored", func(t *testing.T) {
		t.Setenv(EnvLoginRateLimit, "42")
		if got := mustResolve(t, Flags{}).LoginRateLimit; got != 42 {
			t.Errorf("limit = %d, want 42", got)
		}
	})
}

// TestMemoryBudgetPctRefusesAnythingButAPercentage covers the percentage that decides how much of the
// machine MIKE may occupy: a value that does not parse refuses the boot and names the variable, instead
// of falling back to the default share.
func TestMemoryBudgetPctRefusesAnythingButAPercentage(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"", DefaultMemoryBudgetPct},
		{"42", 42},
		{"1", 1},
		{"100", 100},
	} {
		t.Run("MIKE_MEMORY_BUDGET_PCT="+tc.raw, func(t *testing.T) {
			t.Setenv(EnvMemoryBudgetPct, tc.raw)
			if got := mustResolve(t, Flags{}).MemoryBudgetPct; got != tc.want {
				t.Errorf("pct = %d, want %d", got, tc.want)
			}
		})
	}
	for _, raw := range []string{"0", "101", "-3", "ninety", "90.5"} {
		t.Run("refuses "+raw, func(t *testing.T) {
			if msg := mustFailResolve(t, raw); !strings.Contains(msg, EnvMemoryBudgetPct) {
				t.Errorf("error %q must name %s", msg, EnvMemoryBudgetPct)
			}
		})
	}
}

// The build output cap decides how much disk one Dockerfile may fill, so a value that does not count out
// in whole megabytes refuses the boot naming the variable; an empty value is the default.
func TestBuildOutputLimitMBRefusesAnythingButWholeMegabytes(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{"", DefaultBuildOutputLimitMB},
		{"8192", 8192},
		{"1", 1},
		{"262144", 262144},
	} {
		t.Run("MIKE_BUILD_OUTPUT_LIMIT_MB="+tc.raw, func(t *testing.T) {
			t.Setenv(EnvBuildOutputLimitMB, tc.raw)
			if got := mustResolve(t, Flags{}).BuildOutputLimitMB; got != tc.want {
				t.Errorf("limit = %d, want %d", got, tc.want)
			}
		})
	}
	// A cap of 0 or less would be no cap, which is the thing the cap exists to prevent.
	for _, raw := range []string{"0", "-1", "8G", "8192.5", "eight"} {
		t.Run("refuses "+raw, func(t *testing.T) {
			t.Setenv(EnvEncryptionKey, "a-long-enough-test-key")
			t.Setenv(EnvBuildOutputLimitMB, raw)
			_, err := Resolve(Flags{})
			if err == nil {
				t.Fatalf("Resolve accepted %s=%q", EnvBuildOutputLimitMB, raw)
			}
			if !strings.Contains(err.Error(), EnvBuildOutputLimitMB) {
				t.Errorf("error %q must name %s", err.Error(), EnvBuildOutputLimitMB)
			}
		})
	}
}

// How many builds may run at once is a decision about one disk, so an unparseable value refuses the boot.
// Unlike the cap, `0` is a real answer here: it is the absence of a bound, not the absence of a rule.
func TestBuildMaxConcurrentAcceptsZeroAndRefusesNonsense(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"", DefaultBuildMaxConcurrent},
		{"0", 0},
		{"1", 1},
		{"8", 8},
	} {
		t.Run("MIKE_BUILD_MAX_CONCURRENT="+tc.raw, func(t *testing.T) {
			t.Setenv(EnvBuildMaxConcurrent, tc.raw)
			if got := mustResolve(t, Flags{}).BuildMaxConcurrent; got != tc.want {
				t.Errorf("bound = %d, want %d", got, tc.want)
			}
		})
	}
	for _, raw := range []string{"-1", "two", "2.5"} {
		t.Run("refuses "+raw, func(t *testing.T) {
			t.Setenv(EnvEncryptionKey, "a-long-enough-test-key")
			t.Setenv(EnvBuildMaxConcurrent, raw)
			_, err := Resolve(Flags{})
			if err == nil {
				t.Fatalf("Resolve accepted %s=%q", EnvBuildMaxConcurrent, raw)
			}
			if !strings.Contains(err.Error(), EnvBuildMaxConcurrent) {
				t.Errorf("error %q must name %s", err.Error(), EnvBuildMaxConcurrent)
			}
		})
	}
}

func TestFileSizeLimitMBRefusesAnythingButWholeMegabytes(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{"", DefaultFileSizeLimitMB},
		{"20", 20},
		{"1", 1},
		{"1024", 1024},
	} {
		t.Run("MIKE_FILE_SIZE_LIMIT_MB="+tc.raw, func(t *testing.T) {
			t.Setenv(EnvFileSizeLimitMB, tc.raw)
			if got := mustResolve(t, Flags{}).FileSizeLimitMB; got != tc.want {
				t.Errorf("limit = %d, want %d", got, tc.want)
			}
		})
	}
	for _, raw := range []string{"0", "-1", "20M", "2.5", "twenty"} {
		t.Run("refuses "+raw, func(t *testing.T) {
			t.Setenv(EnvEncryptionKey, "a-long-enough-test-key")
			t.Setenv(EnvFileSizeLimitMB, raw)
			_, err := Resolve(Flags{})
			if err == nil {
				t.Fatalf("Resolve accepted %s=%q", EnvFileSizeLimitMB, raw)
			}
			if !strings.Contains(err.Error(), EnvFileSizeLimitMB) {
				t.Errorf("error %q must name %s", err.Error(), EnvFileSizeLimitMB)
			}
		})
	}
	t.Run("the flag outranks the variable", func(t *testing.T) {
		t.Setenv(EnvFileSizeLimitMB, "64")
		if got := mustResolve(t, Flags{FileSizeLimitMB: 5}).FileSizeLimitMB; got != 5 {
			t.Errorf("limit = %d, want the flag's 5", got)
		}
	})
	t.Run("refuses a negative flag", func(t *testing.T) {
		t.Setenv(EnvEncryptionKey, "a-long-enough-test-key")
		_, err := Resolve(Flags{FileSizeLimitMB: -1})
		if err == nil {
			t.Fatal("Resolve accepted --file-size-limit-mb=-1")
		}
		if !strings.Contains(err.Error(), "--file-size-limit-mb") {
			t.Errorf("error %q must name --file-size-limit-mb", err.Error())
		}
	})
	t.Run("bytes are the megabytes", func(t *testing.T) {
		c := mustResolve(t, Flags{FileSizeLimitMB: 3})
		if c.FileSizeLimitBytes() != 3<<20 {
			t.Errorf("FileSizeLimitBytes() = %d, want %d", c.FileSizeLimitBytes(), int64(3)<<20)
		}
	})
}

// mustFailResolve resolves with MIKE_MEMORY_BUDGET_PCT=raw and returns the error text, failing the
// test when the boot was accepted.
func mustFailResolve(t *testing.T, raw string) string {
	t.Helper()
	t.Setenv(EnvEncryptionKey, "a-long-enough-test-key")
	t.Setenv(EnvMemoryBudgetPct, raw)
	_, err := Resolve(Flags{})
	if err == nil {
		t.Fatalf("Resolve accepted %s=%q", EnvMemoryBudgetPct, raw)
	}
	return err.Error()
}
