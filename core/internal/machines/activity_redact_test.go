//go:build !windows

package machines

import (
	"context"
	"strings"
	"testing"
	"time"
)

// MCP command text in the PC activity log must not keep secrets.
func TestRunCommandActivityRedactsSecrets(t *testing.T) {
	f, v := mcpFixture(t)
	secret := "sk-abcdefghijklmnopqrstuvwxyz12345"
	cmd := "printf ok; echo " + secret
	if _, err := f.svc.RunCommand(context.Background(), v.ID, testActor, cmd, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	for _, a := range f.svc.Activity(v.ID) {
		if a.Action != "Command by "+testActor.Name {
			continue
		}
		if strings.Contains(a.Detail, secret) || strings.Contains(a.Detail, "sk-abcdef") {
			t.Fatalf("activity detail carries the secret: %q", a.Detail)
		}
		if !strings.Contains(a.Detail, "[REDACTED]") {
			t.Fatalf("activity detail was not redacted: %q", a.Detail)
		}
		return
	}
	t.Fatal("no Command activity recorded")
}
