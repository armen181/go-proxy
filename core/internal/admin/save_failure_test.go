package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/users"
	"github.com/goproxy/goproxy-core/internal/vpn"
)

// A change of an account or user that could not be written to config.json is
// answered with an error, never with a success that is gone after a restart.
func TestFailedSavesAreReported(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	reg := users.NewRegistry()
	srv.opts.Users = reg
	bob, _, err := reg.Create("Bob", true, 0, 0, 0, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.opts.Save = func() error { return errors.New("no space left on device") }
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	acct := srv.opts.Registry.List()[0].ID
	for _, tc := range []struct {
		method, path string
		body         map[string]any
	}{
		{http.MethodPost, "/api/users", map[string]any{"name": "Alice"}},
		{http.MethodPatch, "/api/users/" + bob.ID, map[string]any{"name": "Rob"}},
		{http.MethodPost, "/api/users/" + bob.ID + "/regenerate-token", nil},
		{http.MethodDelete, "/api/users/" + bob.ID, nil},
		{http.MethodPut, "/api/accounts/order", map[string]any{"order": []string{acct}}},
		{http.MethodPut, "/api/accounts", map[string]any{"id": acct, "name": "Renamed"}},
		{http.MethodDelete, "/api/accounts/" + acct, nil},
	} {
		resp := authReq(t, tc.method, ts.URL+tc.path, testToken, tc.body)
		body := bodyOf(t, resp)
		var got struct{ Error, Token string }
		_ = json.Unmarshal([]byte(body), &got)
		if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(got.Error, "no space left on device") || got.Token != "" {
			t.Errorf("%s %s = %d %s, want 500 with the reason", tc.method, tc.path, resp.StatusCode, body)
		}
	}
	// The user that was never saved does not stay in memory either.
	for _, u := range reg.List() {
		if u.Name == "Alice" {
			t.Error("the user whose creation failed still exists")
		}
	}
}

// An account that could not be saved is not kept in memory.
func TestFailedSaveDoesNotAddAccount(t *testing.T) {
	zen := mockZenUsage(t, map[string]string{"sk-test-new": `{"usage":{}}`})
	srv, reg, _, _, _, _ := buildAdminWithClient(t, upstream.New(zen.URL))
	srv.opts.Save = func() error { return errors.New("no space left on device") }
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	before := len(reg.List())
	resp := authReq(t, http.MethodPost, ts.URL+"/api/accounts", testToken, map[string]any{"name": "New", "key": "sk-test-new"})
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusInternalServerError || !strings.Contains(body, "not added") {
		t.Fatalf("POST /api/accounts = %d %s, want 500", resp.StatusCode, body)
	}
	if n := len(reg.List()); n != before {
		t.Fatalf("%d accounts, want %d", n, before)
	}
}

// Disabling or deleting an account stops its VPN container; enabling it starts
// one again.
func TestAccountChangesReachTheVPN(t *testing.T) {
	srv, reg, _, _, _, _ := buildAdmin(t)
	// A docker command that keeps one file per running container.
	bin, running := t.TempDir(), t.TempDir()
	script := `#!/bin/sh
for last; do :; done
case "$1" in
run) while [ "$1" != --name ]; do shift; done; : > "` + running + `/$2"; echo cid ;;
rm) rm -f "` + running + `/$last" ;;
port) echo 127.0.0.1:40001 ;;
inspect) [ -e "` + running + `/$last" ] || { echo "No such object"; exit 1; }
  case "$*" in *State.Running*) echo true ;; esac ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	m := vpn.NewDockerManager(t.TempDir(), nil)
	t.Cleanup(m.Close)
	srv.opts.DockerVPN = m
	profile := &config.AccountVPNConfig{Enabled: true, OVPN: "client\nremote 1.2.3.4 1194\n"}
	if _, err := reg.Update("a1", accounts.UpdatePatch{VPN: &profile}); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	expect := func(step string, want int) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			names, _ := os.ReadDir(running)
			n := len(names)
			if n == want {
				return
			}
			if time.Now().After(end) {
				t.Fatalf("%s: %d containers, want %d", step, n, want)
			}
		}
	}
	put := func(enabled bool) {
		t.Helper()
		resp := authReq(t, http.MethodPut, ts.URL+"/api/accounts", testToken, map[string]any{"id": "a1", "enabled": enabled})
		if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK {
			t.Fatalf("PUT = %d %s", resp.StatusCode, body)
		}
	}
	put(true)
	expect("enabled", 1)
	put(false)
	expect("disabled", 0)
	put(true)
	expect("enabled again", 1)
	resp := authReq(t, http.MethodDelete, ts.URL+"/api/accounts/a1", testToken, nil)
	if body := bodyOf(t, resp); resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE = %d %s", resp.StatusCode, body)
	}
	expect("deleted", 0)
}
