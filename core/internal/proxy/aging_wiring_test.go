package proxy

import (
	"io"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// TestAgingActiveWithNilState: tool-result aging runs whenever it is enabled,
// even without retention state (Options.Aging nil, the default install with
// retention TTL 0). The receipt must reach the upstream body.
func TestAgingActiveWithNilState(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}

	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	settings := config.DefaultSettings()
	settings.ToolResultAging = &config.ToolResultAgingSettings{Enabled: true, MinBytes: 32 << 10, Frontier: 4}
	srv, _, _, _ := buildProxy(t, z, accts, nil, settings)
	if srv.opts.Aging != nil {
		t.Fatal("precondition: aging state must be nil for this test")
	}
	ts := setupServer(t, srv)

	reqBody, big := agingToolBody()
	resp := doChat(t, ts.URL, reqBody)
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	upstreamBody := z.lastBody("/v1/chat/completions")
	if !strings.Contains(upstreamBody, "Older tool result compacted by GoProxy") {
		t.Fatalf("upstream body missing receipt with nil aging state: %s", upstreamBody)
	}
	if strings.Contains(upstreamBody, big) {
		t.Fatalf("upstream body still carries the full original bytes")
	}
}
