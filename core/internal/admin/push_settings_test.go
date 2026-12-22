package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

func pushFixture(t *testing.T) (*Server, *httptest.Server, *config.LiveConfig) {
	t.Helper()
	srv, _, _, _, _, live := buildAdmin(t)
	if _, err := live.Update(func(c *config.Config) error {
		c.Settings.Push = &config.PushSettings{NtfyURL: "https://ntfy.sh/secret-topic",
			GotifyURL: "https://me:secret-pass@gotify.example.test/g", GotifyToken: "sk-test-secret-gotify",
			WebhookURL: "https://secret-sub.hooks.example.test/secret-path?k=secret-key", WaitMinutes: 15}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return srv, ts, live
}

func putSettings(t *testing.T, ts *httptest.Server, body string) map[string]any {
	t.Helper()
	resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, json.RawMessage(body))
	raw := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT %s: %d %s", body, resp.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// Who knows an ntfy topic can read every notification, and a webhook URL
// usually carries its key. No answer has them; it says that they are set.
func TestPushSecretsAreNotReturned(t *testing.T) {
	_, ts, _ := pushFixture(t)
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/state", ""},
		{http.MethodGet, "/api/settings", ""},
		{http.MethodPut, "/api/settings", `{"push":{"waitMinutes":15}}`},
		{http.MethodGet, "/api/export/config", ""},
		{http.MethodGet, "/api/export/config?keys=1", ""},
	} {
		var in any
		if c.body != "" {
			in = json.RawMessage(c.body)
		}
		resp := authReq(t, c.method, ts.URL+c.path, testToken, in)
		body := bodyOf(t, resp)
		if resp.StatusCode != http.StatusOK || strings.Contains(body, "secret-") {
			t.Errorf("%s %s: status %d, secrets in the answer: %v", c.method, c.path, resp.StatusCode, strings.Contains(body, "secret-"))
		}
		var doc struct {
			Push     map[string]any
			Settings struct{ Push map[string]any }
		}
		if err := json.Unmarshal([]byte(body), &doc); err != nil {
			t.Fatal(err)
		}
		push := doc.Push
		if push == nil {
			push = doc.Settings.Push
		}
		if strings.Contains(c.path, "export") {
			continue // a document for an import, not a view
		}
		want := map[string]any{"ntfyUrl": "", "hasNtfyUrl": true, "ntfyHost": "ntfy.sh", "webhookUrl": "", "hasWebhookUrl": true,
			"webhookHost": "….example.test", "gotifyUrl": "https://gotify.example.test/g", "hasGotifyToken": true, "waitMinutes": 15.0, "skipJobs": false}
		for k, v := range want {
			if push[k] != v {
				t.Errorf("%s %s: push.%s = %v, want %v", c.method, c.path, k, push[k], v)
			}
		}
	}
}

func TestPushSaveKeepsWhatIsBlankAndClearsWhatIsNull(t *testing.T) {
	_, ts, live := pushFixture(t)
	saved := *live.Get().Settings.Push
	// The web form as it is after opening it: empty secrets, the shown address.
	putSettings(t, ts, `{"push":{"ntfyUrl":"","gotifyUrl":"https://gotify.example.test/g","gotifyToken":"","webhookUrl":"","waitMinutes":15}}`)
	if got := *live.Get().Settings.Push; got != saved {
		t.Fatalf("push after an unchanged save = %+v", got)
	}
	putSettings(t, ts, `{"push":{"skipJobs":true}}`)
	saved.SkipJobs = true
	if got := *live.Get().Settings.Push; got != saved {
		t.Fatalf("push after a one-key save = %+v", got)
	}
	putSettings(t, ts, `{"push":{"ntfyUrl":"https://ntfy.sh/other","gotifyUrl":"https://gotify2.example.test","webhookUrl":null}}`)
	saved.NtfyURL, saved.GotifyURL, saved.WebhookURL = "https://ntfy.sh/other", "https://gotify2.example.test", ""
	if got := *live.Get().Settings.Push; got != saved {
		t.Fatalf("push after a change = %+v", got)
	}
	putSettings(t, ts, `{"push":null}`)
	if got := live.Get().Settings.Push; got != nil {
		t.Fatalf("push after null = %+v", got)
	}
}

func TestImportKeepsPushSecrets(t *testing.T) {
	_, ts, live := pushFixture(t)
	saved := *live.Get().Settings.Push
	for _, change := range []func(settings map[string]any){
		func(map[string]any) {},
		func(s map[string]any) { delete(s, "push") }, // a document from before push existed
	} {
		var doc map[string]any
		if err := json.Unmarshal([]byte(bodyOf(t, authReq(t, http.MethodGet, ts.URL+"/api/export/config?keys=1", testToken, nil))), &doc); err != nil {
			t.Fatal(err)
		}
		change(doc["settings"].(map[string]any))
		resp := authReq(t, http.MethodPost, ts.URL+"/api/import/config", testToken, doc)
		if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK {
			t.Fatalf("import: %d %s", resp.StatusCode, body)
		}
		if got := live.Get().Settings.Push; got == nil || *got != saved {
			t.Fatalf("push after the import = %+v, want %+v", got, saved)
		}
	}
}

func TestMachineAlertMinutesIsShownAsItWorks(t *testing.T) {
	srv, ts, _ := pushFixture(t)
	for _, c := range []struct {
		put  string
		want float64
	}{{`{}`, 5}, {`{"machineAlertMinutes":20}`, 20}, {`{"machineAlertMinutes":-7}`, -1}, {`{"machineAlertMinutes":0}`, 5}, {`{"machineAlertMinutes":null}`, 5}} {
		out := putSettings(t, ts, c.put)
		if out["machineAlertMinutes"] != c.want {
			t.Errorf("PUT %s: machineAlertMinutes = %v, want %v", c.put, out["machineAlertMinutes"], c.want)
		}
		st := srv.buildState(false)["settings"].(map[string]any)
		if st["machineAlertMinutes"] != int(c.want) {
			t.Errorf("state after %s: machineAlertMinutes = %v, want %v", c.put, st["machineAlertMinutes"], c.want)
		}
	}
}

func TestMaskHost(t *testing.T) {
	for in, want := range map[string]string{
		"https://ntfy.sh/topic":               "ntfy.sh",
		"https://k3y.m.pipedream.example/x":   "….pipedream.example",
		"http://192.168.0.9:8080/topic":       "192.168.0.9",
		"http://[fd00::1]/topic":              "fd00::1",
		"http://nas/topic":                    "nas",
		"":                                    "",
		"not a url with secret-words in it %": "",
	} {
		if got := maskHost(in); got != want {
			t.Errorf("maskHost(%q) = %q, want %q", in, got, want)
		}
	}
}
