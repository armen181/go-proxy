//go:build !windows

package machines

import (
	"context"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
)

// An unconfirmed PC's pending host key is persisted, so after a restart the
// user can still confirm it instead of being stuck with no fingerprint.
func TestPendingHostKeySurvivesRestart(t *testing.T) {
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.add(t)
	if v.PendingKey == nil {
		t.Fatal("no pending key after Add")
	}
	cfg, err := config.Load(f.path, "")
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	live2 := config.NewLiveConfig(cfg)
	svc2 := New(Options{
		Live:    live2,
		Save:    func() error { return live2.Get().Save(f.path, "") },
		Comment: "goproxy@test",
	})
	got, ok := svc2.Get(v.ID)
	if !ok {
		t.Fatal("machine missing after restart")
	}
	if got.PendingKey == nil || got.PendingKey.Fingerprint != v.PendingKey.Fingerprint {
		t.Fatalf("pending key after restart = %+v, want fingerprint %s", got.PendingKey, v.PendingKey.Fingerprint)
	}
	if err := svc2.ConfirmHostKey(v.ID, got.PendingKey.Fingerprint); err != nil {
		t.Fatalf("ConfirmHostKey after restart: %v", err)
	}
	after, _ := svc2.Get(v.ID)
	if !after.Confirmed || after.PendingKey != nil {
		t.Fatalf("after confirm: %+v", after)
	}
}

// An unconfirmed PC from an older config (no persisted pending key) gets its
// host key re-probed on demand instead of staying stuck.
func TestEnsurePendingReProbesLegacyMachine(t *testing.T) {
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.add(t)
	if _, err := f.live.Update(func(c *config.Config) error {
		c.Machines[0].PendingHostKey = ""
		c.Machines[0].PendingHostKeyChanged = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.live.Get().Save(f.path, ""); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(f.path, "")
	if err != nil {
		t.Fatal(err)
	}
	live2 := config.NewLiveConfig(cfg)
	svc2 := New(Options{
		Live:    live2,
		Save:    func() error { return live2.Get().Save(f.path, "") },
		Comment: "goproxy@test",
	})
	got, _ := svc2.Get(v.ID)
	if got.PendingKey != nil {
		t.Fatalf("test setup left a pending key: %+v", got.PendingKey)
	}
	reprobed, ok := svc2.EnsurePending(context.Background(), v.ID)
	if !ok || reprobed.PendingKey == nil || reprobed.PendingKey.Fingerprint != v.PendingKey.Fingerprint {
		t.Fatalf("EnsurePending = %+v, want fingerprint %s", reprobed, v.PendingKey.Fingerprint)
	}
}
