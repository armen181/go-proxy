package admin

import (
	"net/url"
	"os"
	"testing"

	"github.com/goproxy/goproxy-core/internal/upstream"
)

// TestMain points the docs page at a closed loopback port for the whole
// package, so a fetch fails fast instead of reaching opencode.ai.
func TestMain(m *testing.M) {
	upstream.SetDocsURL("http://127.0.0.1:1/docs-unreachable-in-tests")
	os.Exit(m.Run())
}

// Admin tests must never reach the real opencode docs page: the /api/state
// background refresh fetches upstream.DocsURL() for any test that does not stub
// it. Tests that need docs still point DocsURL at their own fake and restore it.
func TestAdminTestsUseLocalDocs(t *testing.T) {
	u, err := url.Parse(upstream.DocsURL())
	if err != nil {
		t.Fatalf("DocsURL %q: %v", upstream.DocsURL(), err)
	}
	if h := u.Hostname(); h != "127.0.0.1" {
		t.Fatalf("admin tests fetch docs from %q, want a loopback address", h)
	}
}
