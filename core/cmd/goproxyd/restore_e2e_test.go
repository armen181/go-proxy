package main

import (
	"bytes"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/backup"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
)

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// oldBackup is a backup of a GoProxy with a user "Alice".
func oldBackup(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	st, err := store.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := os.WriteFile(filepath.Join(dir, config.AdminCredentialsFile), []byte(`{"username":"alice","password":"test-password-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.New()
	cfg.Users = []config.User{{ID: "u1", Name: "Alice", TokenHash: "h", Enabled: true}}
	s := &backup.Service{
		DataDir: dir, Config: func() *config.Config { return cfg }, Store: st, Sessions: sessions.New(""),
		SaveState: func() {}, ConfigPassword: func() string { return "" },
	}
	var b bytes.Buffer
	if err := s.Write(&b, "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// The whole way in a real goproxyd: the restore is answered, the same process
// comes back with the data of the backup, on its own port, with the admin
// token that came through stdin; a stop signal then ends it.
func TestRestoreRestartsTheDaemon(t *testing.T) {
	file := oldBackup(t)
	dir := t.TempDir()
	cfg := config.New()
	cfg.Settings.ProxyPort, cfg.Settings.AdminPort = freePort(t), freePort(t)
	if err := cfg.Save(filepath.Join(dir, "config.json"), "test-config-password"); err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewServer(http.NotFoundHandler())
	defer provider.Close()
	cmd := exec.Command(os.Args[0], "--config", filepath.Join(dir, "config.json"), "--upstream", provider.URL,
		"--commandcode-upstream", provider.URL, "--open-design-upstream", provider.URL, "--open-design-control-upstream", provider.URL)
	// No call can leave this computer: everything else goes to a closed port.
	cmd.Env = append(os.Environ(), "GOPROXYD_TEST=daemon", "GOPROXYD_TEST_PARENT="+strconv.Itoa(os.Getpid()), "HOME="+dir, "GOPROXY_PASSWORD=test-config-password", "GOPROXY_ADMIN_TOKEN=",
		"HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "NO_PROXY=127.0.0.1")
	cmd.Stdin = strings.NewReader("test-admin-token\n")
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	stopped := false
	defer func() {
		if !stopped {
			_ = cmd.Process.Kill()
			<-ended
		}
		if t.Failed() {
			t.Logf("log of goproxyd:\n%s", log.String())
		}
	}()

	base := "http://" + net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Settings.AdminPort))
	call := func(method, path, contentType string, body io.Reader) (int, string) {
		req, _ := http.NewRequest(method, base+path, body)
		req.Header.Set("Authorization", "Bearer test-admin-token")
		req.Header.Set("Content-Type", contentType)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	waitUsers := func(want string) {
		t.Helper()
		var code int
		var body string
		for end := time.Now().Add(30 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if code, body = call("GET", "/api/users", "", nil); code == http.StatusOK && strings.Contains(body, want) {
				return
			}
		}
		t.Fatalf("users = %d %s, want %s", code, body, want)
	}
	waitUsers(`[]`)

	var form bytes.Buffer
	w := multipart.NewWriter(&form)
	_ = w.WriteField("passphrase", "correct horse battery")
	part, _ := w.CreateFormFile("file", "x.gpbackup")
	_, _ = part.Write(file)
	_ = w.Close()
	if code, body := call("POST", "/api/backup/restore", w.FormDataContentType(), &form); code != http.StatusOK {
		t.Fatalf("restore = %d %s", code, body)
	}
	waitUsers("Alice")
	if _, body := call("GET", "/api/audit", "", nil); !strings.Contains(body, "Restored the backup of ") {
		t.Errorf("history = %s", body)
	}
	select {
	case err := <-ended:
		stopped = true
		t.Fatalf("the process ended: %v", err)
	default:
	}
	got, err := config.Load(filepath.Join(dir, "config.json"), "test-config-password")
	if err != nil || len(got.Users) != 1 || got.Settings.AdminPort != cfg.Settings.AdminPort {
		t.Errorf("config = %v, %v", got, err)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "config.json")); bytes.Contains(raw, []byte("Alice")) {
		t.Error("the restored config is not encrypted")
	}
	if kept, _ := filepath.Glob(filepath.Join(dir, "before-restore-*", "config.json")); len(kept) != 1 {
		t.Errorf("replaced configs: %v", kept)
	}

	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case err := <-ended:
		stopped = true
		if err != nil {
			t.Errorf("after a stop signal: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Error("a restarted goproxyd does not stop")
	}
}
