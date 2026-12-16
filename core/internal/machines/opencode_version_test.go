//go:build !windows

package machines

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// setVersion makes the fake opencode report another version. An installed
// copy in ~/.opencode/bin is what GoProxy uses, so it is placed there.
func (af *actFixture) setVersion(t *testing.T, version string) string {
	t.Helper()
	dir := filepath.Join(af.srv.Home, ".opencode", "bin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(af.srv.Bin, "opencode"))
	if err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(string(raw), "opencode 2.5.1", "opencode "+version, 1)
	p := filepath.Join(dir, "opencode")
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeCurl records the URL and hands out an "installer" that puts opencode
// 2.5.1 in ~/.opencode/bin. With fail, the download fails.
func (af *actFixture) fakeCurl(t *testing.T, fail bool) {
	t.Helper()
	body := `#!/bin/sh
echo "$*" >> '` + af.ctl + `/curl'
out=
while [ $# -gt 0 ]; do case "$1" in -o) out=$2; shift ;; esac; shift; done
`
	if fail {
		body += "exit 22\n"
	} else {
		body += `s='mkdir -p "$HOME/.opencode/bin"; sed "s/opencode [0-9.]*\"/opencode 2.5.1\"/" "` + filepath.Join(af.srv.Bin, "opencode") + `" > "$HOME/.opencode/bin/opencode"; chmod 755 "$HOME/.opencode/bin/opencode"'
if [ -n "$out" ]; then printf '%s\n' "$s" > "$out"; else printf '%s\n' "$s"; fi
`
	}
	if err := os.WriteFile(filepath.Join(af.srv.Bin, "curl"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (af *actFixture) curlCalls(t *testing.T) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(af.ctl, "curl"))
	return string(b)
}

// opencode.ai/install only installs OpenCode 1, which cannot sign in to
// GoProxy; OpenCode 2 has its own installer.
func TestInstallUsesOpencode2Installer(t *testing.T) {
	af := newActFixture(t)
	af.fakeCurl(t, false)
	job := af.run(t, ActionInstall, ActionParams{})
	if !job.OK {
		t.Fatalf("job = %+v", job)
	}
	if got := af.curlCalls(t); !strings.Contains(got, "https://opencode.ai/v2/install") {
		t.Fatalf("installer = %q, want https://opencode.ai/v2/install", got)
	}
}

func TestInstallReportsFailedDownload(t *testing.T) {
	af := newActFixture(t)
	af.fakeCurl(t, true)
	if job := af.run(t, ActionInstall, ActionParams{}); job.OK {
		t.Fatal("a failed download was reported as a successful install")
	}
}

func TestUpdateMovesOpencode1To2AndKeepsACopy(t *testing.T) {
	af := newActFixture(t)
	af.fakeCurl(t, false)
	p := af.setVersion(t, "1.18.32")
	job := af.run(t, ActionUpdate, ActionParams{})
	if !job.OK {
		t.Fatalf("job = %+v", job)
	}
	if !strings.Contains(af.curlCalls(t), "https://opencode.ai/v2/install") || strings.Contains(af.calls(t), "upgrade") {
		t.Fatalf("curl %q, opencode calls %q: want the OpenCode 2 installer, not upgrade", af.curlCalls(t), af.calls(t))
	}
	old, err := os.ReadFile(p + "-1.18.32.bak")
	if err != nil || !strings.Contains(string(old), "1.18.32") {
		t.Fatalf("no copy of the old program: %v", err)
	}
}

func TestUpdateOnOpencode2UsesUpgrade(t *testing.T) {
	af := newActFixture(t)
	af.fakeCurl(t, false)
	af.setVersion(t, "2.4.0")
	if job := af.run(t, ActionUpdate, ActionParams{}); !job.OK {
		t.Fatalf("job = %+v", job)
	}
	if !strings.Contains(af.calls(t), "upgrade") || af.curlCalls(t) != "" {
		t.Fatalf("opencode calls %q, curl %q", af.calls(t), af.curlCalls(t))
	}
}

// OpenCode 1 has no GoProxy sign-in and no such web UI service: the actions
// must say so and leave the PC alone.
func TestOpencode1IsRefusedBeforeAnyChange(t *testing.T) {
	for _, a := range []Action{ActionConnect, ActionDisconnect, ActionWebUI} {
		af := newActFixture(t)
		af.setVersion(t, "1.18.32")
		job := af.run(t, a, ActionParams{LAN: true})
		if job.OK || !strings.Contains(job.Error, "1.18.32") || !strings.Contains(job.Error, "OpenCode 2") {
			t.Errorf("%s: job = %+v, want a clear too-old error", a, job)
		}
		if c := strings.TrimSpace(strings.ReplaceAll(af.calls(t), "--version", "")); c != "" {
			t.Errorf("%s ran opencode %q", a, c)
		}
		if _, err := os.Stat(filepath.Join(af.configDir(), "service.json")); err == nil {
			t.Errorf("%s wrote service.json", a)
		}
	}
}

func TestOpencodeTooOld(t *testing.T) {
	for v, want := range map[string]bool{"1.18.32": true, "0.15.3": true, "2.0.0": false, "2.5.1": false, "3.0.0": false, "0.0.0-beta-17236": false, "": false, "dev": false} {
		if got := opencodeTooOld(v); got != want {
			t.Errorf("opencodeTooOld(%q) = %v, want %v", v, got, want)
		}
	}
	if st := ParseStatus([]byte("opencode=/x\nopencode_version=1.18.32\n")); !st.OpencodeTooOld {
		t.Error("status does not flag 1.18.32 as too old")
	}
}

// A .jsonc file without comments is plain JSON and safe to edit.
func TestConnectEditsCommentFreeJSONC(t *testing.T) {
	af := newActFixture(t)
	af.arm(t)
	p := filepath.Join(af.configDir(), "opencode.jsonc")
	if err := os.WriteFile(p, []byte(`{"provider": {"goproxy": {"models": {"qwen": {}}}, "other": {"name": "keep"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if job := af.run(t, ActionConnect, ActionParams{}); !job.OK {
		t.Fatalf("job = %+v", job)
	}
	out, err := os.ReadFile(p)
	if err != nil || strings.Contains(string(out), "goproxy") || !strings.Contains(string(out), `"keep"`) {
		t.Fatalf("file = %s (%v)", out, err)
	}
	if b, _ := filepath.Glob(p + ".bak-goproxy-*"); len(b) != 1 {
		t.Fatalf("backups = %v", b)
	}
}

// A nearly full disk must stop an install before anything is downloaded or
// replaced, and say why.
func TestInstallAndUpdateNeedFreeSpace(t *testing.T) {
	for _, a := range []Action{ActionInstall, ActionUpdate} {
		af := newActFixture(t)
		af.fakeCurl(t, false)
		p := af.setVersion(t, "1.18.32")
		df := "#!/bin/sh\necho 'Filesystem 1024-blocks Used Available Capacity Mounted on'\necho '/dev/x 496000000 495900000 91136 100% /'\n"
		if err := os.WriteFile(filepath.Join(af.srv.Bin, "df"), []byte(df), 0o755); err != nil {
			t.Fatal(err)
		}
		job := af.run(t, a, ActionParams{})
		if job.OK || !strings.Contains(job.Error, "89 MB free") {
			t.Errorf("%s: job = %+v, want a not-enough-space error", a, job)
		}
		if af.curlCalls(t) != "" {
			t.Errorf("%s downloaded anyway", a)
		}
		if _, err := os.Stat(p + "-1.18.32.bak"); err == nil {
			t.Errorf("%s copied the old program onto a full disk", a)
		}
	}
}
