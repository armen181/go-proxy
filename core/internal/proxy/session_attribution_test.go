package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/vision"
)

// Item 5: a request rejected before routing (proxy token 401) still lands in
// its opencode session, not "Other traffic".
func TestProxyTokenRejectionKeepsSessionID(t *testing.T) {
	z := newZenMock(t)
	settings := config.DefaultSettings()
	settings.ProxyToken = "proxy-secret"
	accts := []config.Account{{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true}}
	srv, _, st, _ := buildProxy(t, z, accts, nil, settings)
	srv.opts.Sessions = sessions.New("")
	ts := setupServer(t, srv)

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek-v4-flash","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer wrong-token")
	req.Header.Set("x-opencode-session-id", "sess-401")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", resp.StatusCode)
	}
	recs, err := st.Log.Recent(1)
	if err != nil || len(recs) != 1 {
		t.Fatalf("request log: %v (%d records)", err, len(recs))
	}
	if recs[0].SessionID != "sess-401" {
		t.Fatalf("SessionID = %q, want sess-401 (record landed in Other traffic)", recs[0].SessionID)
	}
}

// Item 6: a vision-bridge read record carries the main request's session.
func TestVisionReadRecordCarriesSession(t *testing.T) {
	z := newZenMock(t)
	z.usageBy["sk-a"] = usageOK
	z.usageBy["sk-vision"] = usageOK
	z.chatBy["sk-a"] = zenResult{status: 200, body: successBody}
	z.chatBy["sk-vision"] = zenResult{status: 200, body: `{"choices":[{"message":{"content":"## Summary\nchart\n## Identification\nbar chart\n## Text\n(no text)\n## Layout\n- chart, center\n## Data\nA: 1\n## Uncertain\n(nothing)"}}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`}
	accts := []config.Account{
		{ID: "acct-a", Name: "A", Key: "sk-a", Enabled: true},
		{ID: "acct-vision", Name: "gpt-5.6-luna", Key: "sk-vision", Enabled: true, Provider: config.ProviderOpenCode},
	}
	srv, _, st, _ := buildProxy(t, z, accts, nil, config.DefaultSettings())
	srv.opts.Sessions = sessions.New("")
	srv.opts.Vision = &vision.Bridge{
		Enabled:    true,
		Capability: func(string) bool { return false },
		Reader:     vision.NewReader(srv.opts.Client, nil, srv.opts.Accounts),
		RankedVision: func() []vision.Engine {
			return []vision.Engine{{AccountID: "acct-vision", Model: "gpt-5.6-luna"}}
		},
	}
	ts := setupServer(t, srv)

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(visionReadBody()))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer incoming-client-key")
	req.Header.Set("x-opencode-session-id", "sess-vision")
	req.Header.Set("x-opencode-parent-session-id", "parent-vision")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	recs, err := st.Log.Recent(10)
	if err != nil {
		t.Fatal(err)
	}
	var visionRec *store.RequestRecord
	for i := range recs {
		if recs[i].AccountID == "acct-vision" {
			visionRec = &recs[i]
		}
	}
	if visionRec == nil {
		t.Fatalf("no vision read record in %d records", len(recs))
	}
	if visionRec.SessionID != "sess-vision" || visionRec.ParentSessionID != "parent-vision" {
		t.Fatalf("vision record session=%q parent=%q, want sess-vision / parent-vision", visionRec.SessionID, visionRec.ParentSessionID)
	}
}
