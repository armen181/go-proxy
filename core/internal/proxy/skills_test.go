package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// TestSkillsAPI: the proxy serves a machine-readable skills index plus the
// Agent Skill document and the llms.txt pointer, all self-describing so a
// coding agent can configure itself against the proxy.
func TestSkillsAPI(t *testing.T) {
	z := newZenMock(t)
	srv, _, _, _ := buildProxy(t, z, nil, nil, config.DefaultSettings())
	ts := setupServer(t, srv)

	get := func(path string) (int, string) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// /skills index is valid JSON pointing at the skill document.
	status, body := get("/skills")
	if status != 200 {
		t.Fatalf("/skills status = %d", status)
	}
	var idx struct {
		Skills []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			URL         string `json:"url"`
			ContentType string `json:"contentType"`
		} `json:"skills"`
		LlmsTxt   string `json:"llmsTxt"`
		Addresses struct {
			RequestedVia string   `json:"requestedVia"`
			Local        string   `json:"local"`
			LAN          []string `json:"lan"`
			LANEnabled   bool     `json:"lanEnabled"`
		} `json:"addresses"`
	}
	if err := json.Unmarshal([]byte(body), &idx); err != nil {
		t.Fatalf("/skills decode: %v", err)
	}
	if len(idx.Skills) != 1 || idx.Skills[0].Name != "goproxy" {
		t.Fatalf("/skills entries = %+v", idx.Skills)
	}
	host := strings.TrimPrefix(ts.URL, "http://")
	// The index advertises the address the caller actually used, so a LAN
	// client gets LAN-correct URLs.
	if idx.Skills[0].URL != "http://"+host+"/skill.md" || idx.Skills[0].ContentType != "text/markdown" {
		t.Fatalf("skill entry = %+v (host %q)", idx.Skills[0], host)
	}
	if idx.Addresses.RequestedVia != "http://"+host || idx.Addresses.Local != "http://127.0.0.1:4880" {
		t.Fatalf("addresses = %+v", idx.Addresses)
	}
	if !strings.HasSuffix(idx.LlmsTxt, "/llms.txt") {
		t.Fatalf("llmsTxt = %q", idx.LlmsTxt)
	}

	// /skill.md teaches discovery, configuration and error semantics, using
	// the caller's address as the primary base URL.
	status, body = get("/skill.md")
	if status != 200 {
		t.Fatalf("/skill.md status = %d", status)
	}
	for _, want := range []string{
		"name: goproxy",
		"Server addresses",
		"requested via `http://" + host + "`",
		"GET http://" + host + "/v1/models",
		"opencode-go/",
		"commandcode/",
		"/v1/chat/completions",
		"/v1/responses",
		"/v1/messages",
		"Retry-After",
		"127.0.0.1:4880/v1",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/skill.md missing %q", want)
		}
	}

	// /llms.txt points at the skill document.
	status, body = get("/llms.txt")
	if status != 200 || !strings.Contains(body, "/skill.md") {
		t.Fatalf("/llms.txt status=%d body=%.200s", status, body)
	}

	// Non-GET is rejected.
	resp, err := http.Post(ts.URL+"/skills", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /skills: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /skills status = %d, want 405", resp.StatusCode)
	}
}
