package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCloneConfigCopiesMachines(t *testing.T) {
	c := New()
	c.Machines = []Machine{{ID: "m1", Name: "Office", Host: "192.168.1.5", Port: 22, User: "alice", HostKey: "ssh-ed25519 AAAA"}}
	c.SSHIdentity = &SSHIdentity{PrivateKeyPEM: "pem", PublicKey: "ssh-ed25519 BBBB goproxy"}

	cp := cloneConfig(c)
	cp.Machines[0].Name = "changed"
	cp.SSHIdentity.PublicKey = "changed"
	if c.Machines[0].Name != "Office" {
		t.Fatalf("clone shares Machines backing array")
	}
	if c.SSHIdentity.PublicKey != "ssh-ed25519 BBBB goproxy" {
		t.Fatalf("clone shares SSHIdentity")
	}
}

func TestMachinesOmittedWhenEmpty(t *testing.T) {
	b, err := json.Marshal(New())
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); strings.Contains(s, "machines") || strings.Contains(s, "sshIdentity") {
		t.Fatalf("empty machine fields serialised: %s", s)
	}
}
