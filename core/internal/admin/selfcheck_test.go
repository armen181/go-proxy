package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/backup"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/sshx"
	"github.com/goproxy/goproxy-core/internal/vpn"
)

var checkNow = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

// healthy is a GoProxy without a problem.
func healthy() checkFacts {
	return checkFacts{
		now: checkNow, encrypted: true,
		freeBytes: 50 << 30, totalBytes: 100 << 30, clockKnown: true,
		accounts: []accounts.Account{{ID: "a1", Name: "Work", Enabled: true, LastChecked: checkNow}},
		tokens:   []config.APIToken{{ID: "t1", Name: "Pixel", LastUsedAt: checkNow}},
		vpn:      map[string]vpn.Status{"a1": {Enabled: true, Connected: true}},
		nightly:  true, backup: backup.NightlyStatus{Last: checkNow.Add(-5 * time.Hour)},
		pcs: []machines.View{{Machine: config.Machine{ID: "p1", Name: "Studio"}, Confirmed: true, Status: machines.Status{Online: true, DSHService: "active"}}},
	}
}

func TestSelfCheckOfAHealthyGoProxy(t *testing.T) {
	rows := selfCheck(healthy())
	if len(rows) < 6 {
		t.Errorf("%d rows; the page should say what was checked", len(rows))
	}
	for _, r := range rows {
		if r.Level != "ok" || r.Title == "" {
			t.Errorf("%+v", r)
		}
	}
	// Nothing to look at is no problem either: no accounts, PCs or VPN, and no
	// answer yet to compare the clock with.
	for _, r := range selfCheck(checkFacts{now: checkNow, encrypted: true}) {
		if r.Level != "ok" {
			t.Errorf("empty GoProxy: %+v", r)
		}
	}
}

func TestSelfCheckFindsProblems(t *testing.T) {
	pc := func(change func(*machines.View)) func(*checkFacts) {
		return func(f *checkFacts) { change(&f.pcs[0]) }
	}
	acct := func(change func(*accounts.Account)) func(*checkFacts) {
		return func(f *checkFacts) { change(&f.accounts[0]) }
	}
	for name, c := range map[string]struct {
		change             func(*checkFacts)
		level, title, page string
	}{
		"warning":          {func(f *checkFacts) { f.warnings = []string{"the proxy token is short; set a longer one"} }, "warn", "The proxy token is short", "settings"},
		"readable files":   {func(f *checkFacts) { f.openFiles = []string{"config.json", "state.json"} }, "error", "Other users of this computer can read 2 files of GoProxy", ""},
		"last save failed": {func(f *checkFacts) { f.saveErr = errors.New("no space left on device") }, "error", "The last change could not be saved", "settings"},
		"no watchdog":      {func(f *checkFacts) { f.unwatched = true }, "warn", "systemd does not notice when GoProxy hangs", ""},
		"disk low":         {func(f *checkFacts) { f.freeBytes = 900 << 20 }, "warn", "Only 900 MB are free on the disk", ""},
		"disk full":        {func(f *checkFacts) { f.freeBytes = 90 << 20 }, "error", "Only 90 MB are free on the disk", ""},
		"clock fast":       {func(f *checkFacts) { f.clockOffset = 3 * time.Minute }, "warn", "The clock of this computer is 3 min fast", ""},
		"clock slow":       {func(f *checkFacts) { f.clockOffset = -2 * time.Hour }, "error", "The clock of this computer is 2 h slow", ""},
		"key refused":      {acct(func(a *accounts.Account) { a.Invalid = true }), "error", "Work: the provider does not accept the key", "accounts"},
		"usage is old":     {acct(func(a *accounts.Account) { a.Stale = true; a.LastChecked = checkNow.Add(-3 * time.Hour) }), "warn", "Work: no new usage reading for 3 h", "accounts"},
		"vpn down":         {func(f *checkFacts) { f.vpn["a1"] = vpn.Status{Enabled: true, Error: "auth failed"} }, "error", "Work: the VPN is not connected", "accounts"},
		"vpn starting":     {func(f *checkFacts) { f.vpn["a1"] = vpn.Status{Enabled: true} }, "warn", "Work: the VPN is still starting", "accounts"},
		"token unused":     {func(f *checkFacts) { f.tokens[0].LastUsedAt = checkNow.Add(-40 * 24 * time.Hour) }, "warn", "Phone token Pixel was not used for 40 days", "settings"},
		"token never used": {func(f *checkFacts) {
			f.tokens[0].LastUsedAt, f.tokens[0].CreatedAt = time.Time{}, checkNow.Add(-31*24*time.Hour)
		}, "warn", "Phone token Pixel was not used for 31 days", "settings"},
		"backup failed":    {func(f *checkFacts) { f.backup.Error = "the folder /mnt/usb does not exist" }, "error", "The nightly backup did not work", "settings"},
		"dsh failed":       {pc(func(v *machines.View) { v.Status.DSHService = "failed" }), "error", "Studio: DeepSeek Harness has stopped", "machines/p1"},
		"dsh overridden":   {pc(func(v *machines.View) { v.Status.DSHOverridden = true }), "warn", "Studio: DSH does not use GoProxy's settings", "machines/p1"},
		"opencode too old": {pc(func(v *machines.View) { v.Status.OpencodeTooOld = true }), "warn", "Studio: opencode is too old for GoProxy", "machines/p1"},
		"pc disk":          {pc(func(v *machines.View) { v.Status.DiskUsedPercent = 93 }), "warn", "Studio: the disk is 93 % full", "machines/p1"},
		"host key changed": {pc(func(v *machines.View) { v.PendingKey = &sshx.HostKeyError{Changed: true} }), "error", "Studio: the host key has changed", "machines/p1"},
	} {
		f := healthy()
		c.change(&f)
		rows := selfCheck(f)
		if r := rows[0]; r.Level != c.level || r.Title != c.title || r.Page != c.page || r.Detail == "" {
			t.Errorf("%s: first row %+v, want %s %q on page %q", name, r, c.level, c.title, c.page)
		}
		for _, r := range rows[1:] {
			if r.Level != "ok" {
				t.Errorf("%s: one problem gives a second row: %+v", name, r)
			}
		}
	}
}

// What the owner turned off, or a PC that is asleep, is no problem.
func TestSelfCheckLeavesOutWhatIsOff(t *testing.T) {
	f := healthy()
	f.accounts = append(f.accounts, accounts.Account{ID: "a2", Name: "Off", Invalid: true, Stale: true})
	f.vpn["a2"] = vpn.Status{Enabled: true}
	f.vpn["gone"] = vpn.Status{Enabled: true}
	f.vpn["a1"] = vpn.Status{}
	f.pcs[0].Status = machines.Status{}
	f.nightly, f.backup.Error = false, "an old error"
	for _, r := range selfCheck(f) {
		if r.Level != "ok" || strings.Contains(r.Title, "backup") {
			t.Errorf("%+v", r)
		}
	}
	// Just turned on, no backup yet: nothing to say.
	f.nightly, f.backup = true, backup.NightlyStatus{}
	for _, r := range selfCheck(f) {
		if strings.Contains(r.Title, "backup") {
			t.Errorf("%+v", r)
		}
	}
}

// The route puts the facts together, and its button closes the files.
func TestSelfCheckRoute(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	dir := t.TempDir()
	srv.opts.DataDir = dir
	srv.opts.ConfigEncrypted = func() bool { return true }
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	config := filepath.Join(dir, "config.json")
	for name, mode := range map[string]os.FileMode{"config.json": 0o644, "state.json": 0o600} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(config, 0o644); err != nil { // whatever the umask is
		t.Fatal(err)
	}
	get := func(method, path string) (problems int, rows []CheckRow) {
		t.Helper()
		resp := authReq(t, method, ts.URL+path, testToken, nil)
		defer resp.Body.Close()
		var out struct {
			Problems int        `json:"problems"`
			Checks   []CheckRow `json:"checks"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s = %d, %v", method, path, resp.StatusCode, err)
		}
		// How full the disk of this computer is does not matter here.
		rows = slices.DeleteFunc(out.Checks, func(c CheckRow) bool { return strings.Contains(c.Title, "free on the disk") && c.Level != "ok" })
		return out.Problems - (len(out.Checks) - len(rows)), rows
	}
	problems, rows := get("GET", "/api/selfcheck")
	if problems != 1 || rows[0].Action != "fix-permissions" || !strings.Contains(rows[0].Detail, "config.json") {
		t.Fatalf("%d problems, first %+v", problems, rows[0])
	}
	if problems, rows = get("POST", "/api/actions/fix-permissions"); problems != 0 {
		t.Errorf("after the button: %+v", rows[0])
	}
	if fi, err := os.Stat(config); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", fi.Mode(), err)
	}

	srv.opts.Save = func() error { return errors.New("disk full") }
	_ = srv.persistConfig()
	if problems, rows = get("GET", "/api/selfcheck"); problems != 1 || !strings.Contains(rows[0].Detail, "disk full") {
		t.Errorf("after a failed save: %d problems, %+v", problems, rows[0])
	}
	srv.opts.Save = func() error { return nil }
	_ = srv.persistConfig()
	if problems, _ = get("GET", "/api/selfcheck"); problems != 0 {
		t.Error("a later save that worked did not clear it")
	}
}

func TestUnwatchedService(t *testing.T) {
	const service = "0::/user.slice/user-1000.slice/user@1000.service/app.slice/goproxy.service\n"
	env := func(v string) func(string) string { return func(string) string { return v } }
	for _, c := range []struct {
		cgroup, usec string
		want         bool
	}{
		{service, "", true},
		{service, "180000000", false},
		{"0::/user.slice/user-1000.slice/user@1000.service/app.slice/konsole.scope\n", "", false}, // from a terminal
		{"0::/\n", "", false}, // in a container
		{"", "", false},       // not Linux
	} {
		if got := unwatchedService(c.cgroup, env(c.usec)); got != c.want {
			t.Errorf("cgroup %q, watchdog %q: %v", c.cgroup, c.usec, got)
		}
	}
}
