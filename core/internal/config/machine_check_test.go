package config

import "testing"

// TestMachineCheckSecDefaultAndZero: an unset value means the default (60 s),
// while an explicit 0 means "never" and must not fall back to the default.
func TestMachineCheckSecDefaultAndZero(t *testing.T) {
	if got := DefaultSettings().MachineCheckInterval(); got != 60 {
		t.Fatalf("default interval = %d, want 60", got)
	}
	var unset Settings
	if got := unset.MachineCheckInterval(); got != DefaultMachineCheckSec {
		t.Fatalf("unset interval = %d, want %d", got, DefaultMachineCheckSec)
	}
	zero := 0
	off := Settings{MachineCheckSec: &zero}
	if got := off.MachineCheckInterval(); got != 0 {
		t.Fatalf("explicit 0 interval = %d, want 0 (never)", got)
	}
}

// TestMachineCheckSecNormalizeFillsDefault: loading an old config (no key)
// gives the default, so the snapshot always shows an effective value.
func TestMachineCheckSecNormalizeFillsDefault(t *testing.T) {
	c := New()
	c.Settings.MachineCheckSec = nil
	c.Normalize()
	if c.Settings.MachineCheckSec == nil || *c.Settings.MachineCheckSec != DefaultMachineCheckSec {
		t.Fatalf("normalized MachineCheckSec = %v, want %d", c.Settings.MachineCheckSec, DefaultMachineCheckSec)
	}
}

// TestMachineCheckSecValidate: 0 and 15..3600 are allowed; everything else
// between is rejected.
func TestMachineCheckSecValidate(t *testing.T) {
	for _, v := range []int{0, 15, 30, 60, 3600} {
		c := New()
		c.Settings.MachineCheckSec = machineCheckPtr(v)
		if err := c.Validate(); err != nil {
			t.Errorf("machineCheckSec %d: unexpected error %v", v, err)
		}
	}
	for _, v := range []int{-1, 1, 14, 3601, 86400} {
		c := New()
		c.Settings.MachineCheckSec = machineCheckPtr(v)
		if err := c.Validate(); err == nil {
			t.Errorf("machineCheckSec %d: want validation error", v)
		}
	}
}
