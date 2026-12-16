//go:build !windows

package sshx

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
)

// Real servers have several host keys. The owner compares GoProxy's
// fingerprint with the one ssh shows, which is the ed25519 key; a pinned key
// of another type must keep working, and its disappearance is a change.
func TestHostKeyTypeMatchesSSH(t *testing.T) {
	ctx := context.Background()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecKey, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	s.AddHostKey(ecKey)
	ip, port := serverAddr(t, s)
	fp, _, err := ProbeHostKey(ctx, ip, port)
	if err != nil {
		t.Fatal(err)
	}
	if want := ssh.FingerprintSHA256(s.HostKey); fp != want {
		t.Errorf("probe shows %s, want the ed25519 key %s that ssh shows", fp, want)
	}

	ecLine := string(ssh.MarshalAuthorizedKey(ecKey.PublicKey()))
	c, err := Dial(ctx, Target{IP: ip, Port: port, User: "alice", HostKey: ecLine}, ssh.Password("pw"))
	if err != nil {
		t.Fatalf("dial with the ECDSA key pinned: %v", err)
	}
	_ = c.Close()

	only := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip2, port2 := serverAddr(t, only)
	_, err = Dial(ctx, Target{IP: ip2, Port: port2, User: "alice", HostKey: ecLine}, ssh.Password("pw"))
	var hk *HostKeyError
	if !errors.As(err, &hk) || !hk.Changed {
		t.Fatalf("pinned key type gone: err = %v, want a changed-key error", err)
	}
}
