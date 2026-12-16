package admin

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// removedSettingsKeys are settings keys of features that were removed. An old
// phone app may still send them: a PUT must ignore them, and no response may
// carry them.
var removedSettingsKeys = []string{
	"responseCache", "responseCacheMaxMB",
	"mirrorEnabled", "mirrorAccountId", "mirrorModelOverride", "mirrorEndpoint",
	"webhookURL", "webhookSecret", "webhookEvents",
}

func TestPutSettingsIgnoresRemovedKeys(t *testing.T) {
	srv, _, _, _, _, live := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, map[string]any{
		"switchThreshold":     0.9,
		"responseCache":       true,
		"responseCacheMaxMB":  8,
		"mirrorEnabled":       true,
		"mirrorAccountId":     "acct-x",
		"mirrorModelOverride": "grok-4.5",
		"mirrorEndpoint":      "https://opencode.ai/zen/go",
		"webhookURL":          "https://hooks.example.test/x",
		"webhookSecret":       "whsec-old",
		"webhookEvents":       []string{"all.limited"},
	})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT with removed keys: status %d: %s", resp.StatusCode, body)
	}
	if got := live.Get().Settings.SwitchThreshold; got != 0.9 {
		t.Fatalf("known keys in the same PUT must still apply: switchThreshold = %v", got)
	}
	for _, key := range removedSettingsKeys {
		if strings.Contains(string(body), `"`+key+`"`) {
			t.Fatalf("PUT response carries removed key %q: %s", key, body)
		}
	}
}

func TestGetStateHasNoRemovedSettingsKeys(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp := authReq(t, http.MethodGet, ts.URL+"/api/state", testToken, nil)
	defer resp.Body.Close()
	var state map[string]json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(state["settings"], &settings); err != nil {
		t.Fatalf("decode state settings: %v", err)
	}
	for _, key := range removedSettingsKeys {
		if _, ok := settings[key]; ok {
			t.Fatalf("GET /api/state still has removed key %q", key)
		}
	}
}
