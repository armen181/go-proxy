package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type aboutView struct {
	Version, Newest, NewestURL string
	Others                     []struct {
		Name, Address, Version, Uptime, Error string
		Online                                bool
		Accounts                              int
	}
}

func getAbout(t *testing.T, ts *httptest.Server) aboutView {
	t.Helper()
	resp := authReq(t, http.MethodGet, ts.URL+"/api/about", testToken, nil)
	body := bodyOf(t, resp)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var v aboutView
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// The newest release is asked for once a day at most, and only named when it
// is newer. A development build counts as its version.
func TestAboutNewestVersion(t *testing.T) {
	for _, tc := range []struct{ mine, tag, want string }{
		{"1.0.0", "v1.1.0", "1.1.0"},
		{"1.0.0-dev+abc1234", "v1.0.1", "1.0.1"},
		{"1.0.0-dev+abc1234", "v1.0.0", ""},
		{"1.1.0", "v1.1.0", ""},
		{"1.2.0", "v1.1.0", ""},
		{"dev", "v1.1.0", ""},
		{"1.0.0", "<b>9</b>", ""},
		{"1.0.0", "", ""},
	} {
		calls := 0
		rel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			if tc.tag == "" {
				http.NotFound(w, nil)
				return
			}
			_, _ = fmt.Fprintf(w, `{"tag_name":%q,"html_url":"https://evil.example"}`, tc.tag)
		}))
		srv, _, _, _, _, _ := buildAdmin(t)
		ts := httptest.NewServer(srv.Handler())
		srv.opts.Version, srv.opts.ReleaseAPI = tc.mine, rel.URL
		v := getAbout(t, ts)
		getAbout(t, ts)
		if v.Version != tc.mine || v.Newest != tc.want || calls != 1 {
			t.Errorf("%s with %s published: %+v after %d calls", tc.mine, tc.tag, v, calls)
		}
		if strings.Contains(v.NewestURL, "evil") || (tc.want != "") != (v.NewestURL != "") {
			t.Errorf("link %q", v.NewestURL)
		}
		rel.Close()
		ts.Close()
	}
}

// Another GoProxy on the network shows its health and version. It gets a plain
// GET /healthz, no key.
func TestAboutOtherGoProxys(t *testing.T) {
	var asked []string
	pi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.String()+" "+r.Header.Get("Authorization")+r.Header.Get("x-api-key"))
		if r.URL.Path == "/healthz" {
			_, _ = w.Write([]byte(`{"status":"ok","activeAccounts":3,"proxyVersion":"1.0.0","proxyPort":4880,"uptime":"26h3m0s"}`))
		}
	}))
	defer pi.Close()
	odd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }))
	defer odd.Close()
	jump := httptest.NewServer(http.RedirectHandler(pi.URL+"/secret", http.StatusFound))
	defer jump.Close()
	gone := httptest.NewServer(nil)
	gone.Close()
	addr := func(s *httptest.Server) string { return strings.TrimPrefix(s.URL, "http://") }

	srv, _, _, _, _, _ := buildAdmin(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	put := func(list string) (int, string) {
		resp := authReq(t, http.MethodPut, ts.URL+"/api/settings", testToken, json.RawMessage(`{"otherGoProxies":`+list+`}`))
		return resp.StatusCode, bodyOf(t, resp)
	}
	list := fmt.Sprintf(`[{"name":"Orange Pi","address":%q},{"name":"Router","address":%q},{"name":"Jump","address":%q},{"name":"Old","address":%q},{"name":"Out","address":"8.8.8.8:4880"}]`,
		addr(pi), addr(odd), addr(jump), addr(gone))
	if st, body := put(list); st != http.StatusOK {
		t.Fatalf("save: %d %s", st, body)
	}
	start := time.Now()
	v := getAbout(t, ts)
	if len(v.Others) != 5 || time.Since(start) > 4*time.Second {
		t.Fatalf("%+v in %v", v.Others, time.Since(start))
	}
	if o := v.Others[0]; !o.Online || o.Name != "Orange Pi" || o.Version != "1.0.0" || o.Accounts != 3 || o.Uptime != "26h3m0s" || o.Error != "" {
		t.Errorf("Orange Pi: %+v", o)
	}
	for i, want := range map[int]string{1: "not a GoProxy", 2: "not a GoProxy", 3: "does not answer", 4: "address not allowed"} {
		if o := v.Others[i]; o.Online || !strings.Contains(o.Error, want) {
			t.Errorf("%s: %+v, want %q", o.Name, o, want)
		}
	}
	if len(asked) != 1 || asked[0] != "GET /healthz " {
		t.Errorf("asked: %q", asked)
	}
	for _, bad := range []string{
		`[{"name":"","address":"192.168.1.2:4880"}]`, `[{"name":"a","address":""}]`, `[{"name":"a","address":"http://192.168.1.2:4880/x"}]`,
		`[{"name":"a","address":"192.168.1.2:99999"}]`, `[{"name":"` + strings.Repeat("x", 41) + `","address":"192.168.1.2:4880"}]`,
		"[" + strings.Repeat(`{"name":"a","address":"192.168.1.2:4880"},`, 8) + `{"name":"a","address":"192.168.1.2:4880"}]`,
	} {
		if st, _ := put(bad); st != http.StatusBadRequest {
			t.Errorf("accepted: %s", bad)
		}
	}
	if st, _ := put(`[]`); st != http.StatusOK || len(getAbout(t, ts).Others) != 0 {
		t.Error("the list cannot be emptied")
	}
}
