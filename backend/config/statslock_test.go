package config

import (
	"testing"
)

// statResetLockedStore is a store built the way a process with the switch on builds one.
func statResetLockedStore(t *testing.T) *ConfigStore {
	t.Helper()
	_, db := testConfigStoreWithStore(t)
	return NewConfigStore(db, "", "test", sharedSecretBox(), Restrictions{StatReset: true})
}

// The flag rides the config view, because that is where the UI learns to hide the reset.
func TestConfigViewReportsTheStatResetLock(t *testing.T) {
	if got := marshalConfigResponse(t, testConfigStore(t))["stats_reset_restricted"]; got != false {
		t.Errorf("stats_reset_restricted on a store booted without the switch = %v, want false", got)
	}
	if got := marshalConfigResponse(t, statResetLockedStore(t))["stats_reset_restricted"]; got != true {
		t.Errorf("stats_reset_restricted under %s = %v, want true", EnvRestrictStatReset, got)
	}
}
