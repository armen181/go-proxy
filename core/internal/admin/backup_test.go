package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/backup"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sessions"
)

const backupPhrase = "correct horse battery"

// buildBackup is an admin server that can make and restore backups. restarts
// counts how often it was asked to restart.
func buildBackup(t *testing.T) (srv *Server, base, web string, restarts *int) {
	t.Helper()
	srv, _, _, st, _, live := buildAdmin(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, config.AdminCredentialsFile), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	restarts = new(int)
	srv.opts.DataDir = dir
	srv.audit = openAudit(dir, srv.log)
	srv.opts.Backup = &backup.Service{
		DataDir: dir, ConfigPath: filepath.Join(dir, "config.json"), Config: live.Get,
		ConfigPassword: func() string { return "" }, Store: st, Sessions: sessions.New(""), SaveState: func() {},
	}
	srv.opts.Nightly = backup.NewNightly(srv.opts.Backup, nil)
	srv.opts.Restart = func() { *restarts++ }
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	web = srv.sessions.createSession(false)
	srv.sessions.markPassword(web)
	return srv, ts.URL, web, restarts
}

// upload sends a backup file the way the web UI does.
func upload(t *testing.T, url, token, passphrase string, file []byte) (int, string) {
	t.Helper()
	var b bytes.Buffer
	form := multipart.NewWriter(&b)
	_ = form.WriteField("passphrase", passphrase)
	part, err := form.CreateFormFile("file", "my.gpbackup")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(file)
	_ = form.Close()
	req, _ := http.NewRequest(http.MethodPost, url, &b)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", form.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, bodyOf(t, resp)
}

func TestBackupAndRestoreRoutes(t *testing.T) {
	srv, base, web, restarts := buildBackup(t)
	resp := authReq(t, "POST", base+"/api/backup/create", web, map[string]any{"passphrase": backupPhrase})
	name := resp.Header.Get("Content-Disposition")
	file := []byte(bodyOf(t, resp))
	if resp.StatusCode != http.StatusOK || !strings.Contains(name, `filename="goproxy-backup-20`) || !strings.Contains(name, `.gpbackup"`) || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("create = %d, headers %v", resp.StatusCode, resp.Header)
	}

	code, body := upload(t, base+"/api/backup/check", web, backupPhrase, file)
	var p backup.Preview
	if err := json.Unmarshal([]byte(body), &p); err != nil || code != http.StatusOK || p.Accounts != 1 || p.Notes == nil {
		t.Errorf("check = %d %s", code, body)
	}
	if *restarts != 0 {
		t.Error("the check restarts GoProxy")
	}
	for what, c := range map[string]struct {
		passphrase string
		file       []byte
		want       string
	}{
		"a wrong passphrase": {"another passphrase", file, "passphrase does not open"},
		"a cut file":         {backupPhrase, file[:len(file)-9], "damaged"},
		"a picture":          {backupPhrase, []byte("PNG"), "not a GoProxy backup"},
	} {
		for _, route := range []string{"check", "restore"} {
			if code, body := upload(t, base+"/api/backup/"+route, web, c.passphrase, c.file); code != http.StatusBadRequest || !strings.Contains(body, c.want) {
				t.Errorf("%s with %s = %d %s", route, what, code, body)
			}
		}
	}
	if *restarts != 0 {
		t.Fatal("a refused restore restarts GoProxy")
	}
	if code, body := upload(t, base+"/api/backup/restore", web, backupPhrase, file); code != http.StatusOK || !strings.Contains(body, `"restarting":true`) {
		t.Errorf("restore = %d %s", code, body)
	}
	if *restarts != 1 {
		t.Errorf("%d restarts, want 1", *restarts)
	}
	if r, err := backup.ApplyPending(srv.opts.DataDir, srv.opts.Backup.ConfigPath, ""); err != nil || r == nil {
		t.Errorf("nothing is staged for the start: %v, %v", r, err)
	}

	// The history of before is with the replaced files.
	all, _ := filepath.Glob(filepath.Join(srv.opts.DataDir, "before-restore-*", auditFile))
	if len(all) != 1 {
		t.Fatalf("audit logs = %v", all)
	}
	raw, _ := os.ReadFile(all[0])
	if s := string(raw); !strings.Contains(s, "Made a full backup") || !strings.Contains(s, "Restored a backup") || strings.Contains(s, "horse") {
		t.Errorf("audit log = %s", s)
	}
}

// The file holds every key, and a restore replaces every one: each route wants
// a web login with a recent password, and a phone gets none of them.
func TestBackupRoutesNeedThePassword(t *testing.T) {
	srv, base, web, restarts := buildBackup(t)
	_, phone := createAPIToken(t, base, "Pixel")
	stale := srv.sessions.createSession(false)
	srv.sessions.clock = func() time.Time { return time.Now().Add(-time.Hour) }
	srv.sessions.markPassword(stale)
	srv.sessions.clock = nil
	for _, route := range []struct{ method, path string }{
		{"POST", "/api/backup/create"}, {"POST", "/api/backup/check"}, {"POST", "/api/backup/restore"}, {"PUT", "/api/backup/nightly"},
	} {
		for who, c := range map[string]struct {
			token string
			code  int
			text  string
		}{
			"nobody":       {"wrong", http.StatusUnauthorized, "Invalid"},
			"a phone":      {phone, http.StatusForbidden, "web login required"},
			"an old login": {stale, http.StatusUnauthorized, "password required"},
		} {
			resp := authReq(t, route.method, base+route.path, c.token, map[string]any{"passphrase": backupPhrase, "enabled": true})
			if body := bodyOf(t, resp); resp.StatusCode != c.code || !strings.Contains(body, c.text) {
				t.Errorf("%s %s as %s = %d %s", route.method, route.path, who, resp.StatusCode, body)
			}
		}
		if resp := authReq(t, "DELETE", base+route.path, web, nil); resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("DELETE %s = %d", route.path, resp.StatusCode)
		}
	}
	if resp := authReq(t, "GET", base+"/api/backup", phone, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a phone reads the state: %d", resp.StatusCode)
	}
	if *restarts != 0 {
		t.Error("a refused request restarts GoProxy")
	}
}

// A browser that is still sending sees a refusal only as a broken connection,
// so the answer comes after the whole upload.
func TestUploadIsReadBeforeTheAnswer(t *testing.T) {
	srv, base, web, _ := buildBackup(t)
	stale := srv.sessions.createSession(false)
	for _, c := range []struct {
		route, token string
		code         int
	}{{"check", stale, 401}, {"restore", stale, 401}, {"check", web, 400}, {"restore", web, 400}} {
		r, w := io.Pipe()
		form := multipart.NewWriter(w)
		req, _ := http.NewRequest(http.MethodPost, base+"/api/backup/"+c.route, r)
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Content-Type", form.FormDataContentType())
		code := make(chan int, 1)
		go func() {
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				code <- 0
				return
			}
			_ = resp.Body.Close()
			code <- resp.StatusCode
		}()
		_ = form.WriteField("passphrase", backupPhrase)
		part, _ := form.CreateFormFile("file", "x")
		_, _ = part.Write(make([]byte, 1<<20)) // no backup: refused at its first line
		select {
		case got := <-code:
			t.Errorf("%s answered %d while the file was still coming", c.route, got)
		case <-time.After(300 * time.Millisecond):
			_ = errors.Join(form.Close(), w.Close())
			if got := <-code; got != c.code {
				t.Errorf("%s = %d, want %d", c.route, got, c.code)
			}
		}
		_ = w.Close()
	}
}

func TestBackupCreateFails(t *testing.T) {
	srv, base, web, _ := buildBackup(t)
	if resp := authReq(t, "POST", base+"/api/backup/create", web, map[string]any{"passphrase": "short"}); resp.StatusCode != http.StatusBadRequest || !strings.Contains(bodyOf(t, resp), "at least 10") {
		t.Errorf("a short passphrase = %d", resp.StatusCode)
	}
	// Nothing is sent as a file when a file cannot be read.
	if err := os.Remove(filepath.Join(srv.opts.DataDir, config.AdminCredentialsFile)); err != nil {
		t.Fatal(err)
	}
	resp := authReq(t, "POST", base+"/api/backup/create", web, map[string]any{"passphrase": backupPhrase})
	if resp.StatusCode != http.StatusInternalServerError || resp.Header.Get("Content-Disposition") != "" {
		t.Errorf("without a login file = %d %v", resp.StatusCode, resp.Header)
	}
	srv.opts.Backup = nil
	if resp := authReq(t, "POST", base+"/api/backup/create", web, map[string]any{"passphrase": backupPhrase}); resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("without backups = %d", resp.StatusCode)
	}
}

// A download that breaks off must not look like a whole file.
func TestBackupDownloadThatBreaksOff(t *testing.T) {
	rec := httptest.NewRecorder()
	d := &download{w: rec, name: "x.gpbackup"}
	if _, err := io.WriteString(d, "start"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if r := recover(); r != http.ErrAbortHandler {
			t.Errorf("recovered %v, want the connection to be cut", r)
		}
	}()
	d.fail(func() { t.Error("an error text was added to the file") })
}

func TestNightlyRoute(t *testing.T) {
	srv, base, web, _ := buildBackup(t)
	type status struct {
		Nightly struct {
			Enabled, PassphraseSet bool
			Keep                   int
			Folder, DefaultFolder  string
			Last                   *time.Time
			Error                  string
		}
	}
	get := func() (st status) {
		t.Helper()
		resp := authReq(t, "GET", base+"/api/backup", web, nil)
		body := bodyOf(t, resp)
		if err := json.Unmarshal([]byte(body), &st); err != nil || resp.StatusCode != http.StatusOK || strings.Contains(body, "horse") {
			t.Fatalf("GET = %d %s", resp.StatusCode, body)
		}
		return st
	}
	put := func(body map[string]any) (int, string) {
		t.Helper()
		resp := authReq(t, "PUT", base+"/api/backup/nightly", web, body)
		return resp.StatusCode, bodyOf(t, resp)
	}
	if n := get().Nightly; n.Enabled || n.Keep != 7 || n.PassphraseSet || n.Last != nil || n.DefaultFolder != filepath.Join(srv.opts.DataDir, "backups") {
		t.Errorf("at first = %+v", n)
	}
	usb := t.TempDir()
	for what, c := range map[string]struct {
		body map[string]any
		want string
	}{
		"no passphrase":      {map[string]any{"enabled": true, "keep": 7}, "passphrase"},
		"a short passphrase": {map[string]any{"enabled": true, "keep": 7, "passphrase": "short"}, "at least 10"},
		"keep none":          {map[string]any{"enabled": true, "keep": 0, "passphrase": backupPhrase}, "1 to 365"},
		"keep too many":      {map[string]any{"enabled": true, "keep": 366, "passphrase": backupPhrase}, "1 to 365"},
		"a relative folder":  {map[string]any{"enabled": true, "keep": 7, "folder": "backups", "passphrase": backupPhrase}, "full path"},
		"a missing folder":   {map[string]any{"enabled": true, "keep": 7, "folder": usb + "/x", "passphrase": backupPhrase}, "does not exist"},
	} {
		if code, body := put(c.body); code != http.StatusBadRequest || !strings.Contains(body, c.want) {
			t.Errorf("%s = %d %s", what, code, body)
		}
	}
	if n := get().Nightly; n.Enabled || n.PassphraseSet {
		t.Errorf("a refused change was saved: %+v", n)
	}
	saved := 0
	srv.opts.Save = func() error { saved++; return nil }
	if code, body := put(map[string]any{"enabled": true, "keep": 3, "folder": usb, "passphrase": backupPhrase}); code != http.StatusOK || !strings.Contains(body, `"enabled":true`) {
		t.Fatalf("turn on = %d %s", code, body)
	}
	if n := get().Nightly; !n.Enabled || !n.PassphraseSet || n.Keep != 3 || n.Folder != usb || saved != 1 {
		t.Errorf("turned on = %+v, saved %d times", n, saved)
	}
	cfg, _ := json.Marshal(srv.opts.Live.Get())
	if strings.Contains(string(cfg), "horse") {
		t.Error("the passphrase is in the config")
	}

	// The settings route and an import leave it alone: they do not ask for the
	// password. An export does not name the folder.
	if resp := authReq(t, "PUT", base+"/api/settings", web, map[string]any{"nightlyBackup": map[string]any{"enabled": false, "folder": "/tmp"}}); resp.StatusCode != http.StatusOK {
		t.Errorf("settings = %d %s", resp.StatusCode, bodyOf(t, resp))
	}
	export := bodyOf(t, authReq(t, "GET", base+"/api/export/config?keys=1", web, nil))
	if strings.Contains(export, "nightlyBackup") {
		t.Error("the export has the nightly backup")
	}
	export = strings.Replace(export, `"settings": {`, `"settings": {"nightlyBackup":{"enabled":false,"folder":"/tmp"},`, 1)
	if resp := authReq(t, "POST", base+"/api/import/config", web, json.RawMessage(export)); resp.StatusCode != http.StatusOK {
		t.Errorf("import = %d %s", resp.StatusCode, bodyOf(t, resp))
	}
	if n := get().Nightly; !n.Enabled || n.Folder != usb {
		t.Errorf("after settings and import = %+v", n)
	}
	// Off needs nothing else, and keeps the rest for the next time.
	if code, body := put(map[string]any{"enabled": false, "keep": 3, "folder": usb}); code != http.StatusOK {
		t.Errorf("turn off = %d %s", code, body)
	}
	if n := get().Nightly; n.Enabled || !n.PassphraseSet || n.Keep != 3 {
		t.Errorf("turned off = %+v", n)
	}
	srv.opts.Save = func() error { return errors.New("disk full") }
	if code, _ := put(map[string]any{"enabled": true, "keep": 3}); code != http.StatusInternalServerError {
		t.Errorf("a save that fails = %d", code)
	}
}

// The history of the restored GoProxy says that it was restored.
func TestRestoreIsInTheHistory(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	srv := New(Options{DataDir: dir, Restored: &backup.Restored{Manifest: backup.Manifest{Created: at, Computer: "old\npc"}, Before: "before-restore-1"}})
	entries, err := srv.audit.file.RecentRaw(10)
	if err != nil || len(entries) != 1 || entries[0]["action"] != "Restored the backup of 2026-12-20 from old pc. The replaced files are in before-restore-1" {
		t.Errorf("entries = %v, %v", entries, err)
	}
}
