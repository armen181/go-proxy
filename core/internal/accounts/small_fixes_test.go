package accounts

import (
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/quota"
)

// TestRestoreStateSanitizes: state.json is untrusted input on restore. An
// unknown state is dropped, percents are clamped to [0,100], and the advisory
// flag only survives for open-design accounts.
func TestRestoreStateSanitizes(t *testing.T) {
	reg := NewRegistry(nil, nil)
	oc := reg.AddKnown("oc", "sk-test", true, config.ProviderOpenCode)
	od := reg.AddKnown("od", "sk-amr-test", true, config.ProviderOpenDesign)

	snaps := []SnapshotAccount{
		{
			ID: oc.ID, State: quota.State("bogus"), QuotaAdvisory: true,
			Quota: quota.Usage{
				Rolling: quota.Window{Percent: 250},
				Weekly:  quota.Window{Percent: -40},
				Monthly: quota.Window{Percent: 12},
			},
		},
		{
			ID: od.ID, State: quota.StateOK, QuotaAdvisory: true,
			Quota: quota.Usage{Rolling: quota.Window{Percent: 7}},
		},
	}
	reg.RestoreState(snaps)

	got, _ := reg.Get(oc.ID)
	if got.State != quota.StateUnknown {
		t.Errorf("unknown state restored as %q, want %q", got.State, quota.StateUnknown)
	}
	if got.Quota.Rolling.Percent != 100 || got.Quota.Weekly.Percent != 0 || got.Quota.Monthly.Percent != 12 {
		t.Errorf("percents = %v/%v/%v, want 100/0/12",
			got.Quota.Rolling.Percent, got.Quota.Weekly.Percent, got.Quota.Monthly.Percent)
	}
	if got.QuotaAdvisory {
		t.Errorf("advisory flag honoured for a non open-design account")
	}

	gotOD, _ := reg.Get(od.ID)
	if !gotOD.QuotaAdvisory {
		t.Errorf("advisory flag dropped for an open-design account")
	}
	if gotOD.State != quota.StateOK {
		t.Errorf("known state = %q, want ok", gotOD.State)
	}
}
