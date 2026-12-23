package machines

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// newDSHVersionsFixture is a PC with a set up dsh 0.3.0 in the first layout
// (npm is a folder) and a fake npm registry. Files in the PC's home steer it:
// .npm-latest is the newest version, .npm-fails makes the install stop half
// way, .dsh-broken names a version whose program does not run, .web-broken one
// whose web UI does not start.
func newDSHVersionsFixture(t *testing.T) *actFixture {
	t.Helper()
	af := newDSHFixture(t)
	dshLoginWait = 1500 * time.Millisecond
	setUpDSH(t, af)
	d := af.home(".local/share/goproxy/dsh")
	writeFakeDSHInstall(t, af.srv.Home, "0.3.0")
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(d, "node/bin/npm"), `#!/bin/sh
echo "npm $*" >> "$HOME/.npm-calls"
if [ "$1" = view ]; then cat "$HOME/.npm-latest"; exit 0; fi
P=; V=
while [ $# -gt 0 ]; do case "$1" in --prefix) P=$2; shift;; @deepseek-ai/dsh@*) V=${1#@deepseek-ai/dsh@};; esac; shift; done
grep -o '"version": "[^"]*"' "$HOME/.local/share/goproxy/dsh/npm/lib/node_modules/@deepseek-ai/dsh/package.json" > "$HOME/.running-during-install"
mkdir -p "$P/bin" "$P/lib/node_modules/@deepseek-ai/dsh"
[ -e "$HOME/.npm-fails" ] && exit 1
printf '#!/bin/sh\n[ "$(cat "$HOME/.dsh-broken" 2>/dev/null)" != "%s" ]\n' "$V" > "$P/bin/dsh"; chmod 755 "$P/bin/dsh"
printf '{\n  "version": "%s"\n}\n' "$V" > "$P/lib/node_modules/@deepseek-ai/dsh/package.json"
`)
	write(filepath.Join(d, "node/bin/node"), "#!/bin/sh\necho v24.99.0\n")
	write(filepath.Join(af.srv.Bin, "curl"), `#!/bin/sh
for A in linux-x64 linux-arm64 darwin-x64 darwin-arm64; do echo "`+strings.Repeat("0", 64)+`  node-v24.99.0-$A.tar.gz"; done
`)
	// A web UI that does not start prints no login link.
	ctl := filepath.Join(af.srv.Bin, "systemctl")
	old, err := os.ReadFile(ctl)
	if err != nil {
		t.Fatal(err)
	}
	write(ctl, strings.Replace(string(old), "  *restart*)\n", `  *restart*)
    if [ -e "$HOME/.web-broken" ] && grep -q "\"$(cat "$HOME/.web-broken")\"" "$HOME/.local/share/goproxy/dsh/npm/lib/node_modules/@deepseek-ai/dsh/package.json"; then rm -f "$M"; exit 0; fi
`, 1))
	af.latest(t, "0.3.1")
	return af
}

func (af *actFixture) latest(t *testing.T, v string) { t.Helper(); af.put(t, ".npm-latest", v+"\n") }

func (af *actFixture) put(t *testing.T, rel, body string) {
	t.Helper()
	if err := os.WriteFile(af.home(rel), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// versions lists the dsh copies on the PC and the one in use.
func (af *actFixture) versions(t *testing.T) (all, inUse string) {
	t.Helper()
	d := af.home(".local/share/goproxy/dsh")
	ents, err := os.ReadDir(filepath.Join(d, "versions"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	link, err := os.Readlink(filepath.Join(d, "npm"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(names, " "), strings.TrimPrefix(link, "versions/")
}

func (af *actFixture) mustRun(t *testing.T, a Action, p ActionParams) Job {
	t.Helper()
	job := af.run(t, a, p)
	if !job.OK {
		t.Fatalf("%s: %s\n%s", a, job.Error, strings.Join(job.Lines, "\n"))
	}
	return job
}

func (af *actFixture) stored(t *testing.T) config.Machine {
	t.Helper()
	m, ok := af.svc.find(af.machineID)
	if !ok {
		t.Fatal("no PC")
	}
	return m
}

// An update is installed beside the running copy, which nothing touches until
// the new one is complete; the old copy stays for going back.
func TestDSHUpdateKeepsTheRunningCopy(t *testing.T) {
	af := newDSHVersionsFixture(t)
	af.mustRun(t, ActionDSHUpdate, ActionParams{})
	if all, use := af.versions(t); all != "0.3.0 0.3.1" || use != "0.3.1" {
		t.Fatalf("copies %q, in use %q", all, use)
	}
	if got := af.readHome(t, ".running-during-install"); !strings.Contains(got, "0.3.0") {
		t.Fatalf("during the install the running copy was %q", got)
	}
	v, _ := af.svc.Get(af.machineID)
	if v.Status.DSHVersion != "0.3.1" || v.Status.DSHPrevious != "0.3.0" || v.Status.DSHService != "active" {
		t.Fatalf("status %+v", v.Status)
	}

	// Nothing newer: no install, and the way back stays.
	af.put(t, ".npm-calls", "")
	job := af.mustRun(t, ActionDSHUpdate, ActionParams{})
	if calls := af.readHome(t, ".npm-calls"); strings.Contains(calls, "install") {
		t.Fatalf("installed again: %s", calls)
	}
	if out := strings.Join(job.Lines, "\n"); !strings.Contains(out, "0.3.1 is the newest version") {
		t.Fatalf("job says:\n%s", out)
	}
	if v, _ := af.svc.Get(af.machineID); v.Status.DSHPrevious != "0.3.0" {
		t.Fatalf("previous %q", v.Status.DSHPrevious)
	}

	// Only the last two copies stay (about 1 GB each).
	af.latest(t, "0.3.2")
	af.mustRun(t, ActionDSHUpdate, ActionParams{})
	if all, use := af.versions(t); all != "0.3.1 0.3.2" || use != "0.3.2" {
		t.Fatalf("copies %q, in use %q", all, use)
	}
}

// A new version that does not run, or an install that stops half way, changes
// nothing: the running copy and its web UI go on.
func TestDSHUpdateThatFailsChangesNothing(t *testing.T) {
	for _, tc := range []struct{ name, file, body, want string }{
		{"npm fails", ".npm-fails", "x", "npm could not install"},
		{"the program does not run", ".dsh-broken", "0.3.1", "does not run on this PC"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			af := newDSHVersionsFixture(t)
			af.put(t, tc.file, tc.body)
			af.put(t, ".dsh-test-calls", "")
			job := af.run(t, ActionDSHUpdate, ActionParams{})
			if out := strings.Join(job.Lines, "\n"); job.OK || !strings.Contains(out, tc.want) {
				t.Fatalf("ok=%v\n%s", job.OK, out)
			}
			if all, use := af.versions(t); all != "0.3.0" || use != "0.3.0" {
				t.Fatalf("copies %q, in use %q", all, use)
			}
			if calls := af.readHome(t, ".dsh-test-calls"); strings.Contains(calls, "restart") {
				t.Fatalf("the web UI was restarted: %s", calls)
			}
			// The next try starts clean.
			if err := os.Remove(af.home(tc.file)); err != nil {
				t.Fatal(err)
			}
			af.mustRun(t, ActionDSHUpdate, ActionParams{})
			if _, use := af.versions(t); use != "0.3.1" {
				t.Fatalf("in use %q", use)
			}
		})
	}
}

// A copy without its "complete" mark (GoProxy or the PC stopped during the
// install) is not trusted.
func TestDSHUpdateReplacesAHalfInstalledCopy(t *testing.T) {
	af := newDSHVersionsFixture(t)
	half := af.home(".local/share/goproxy/dsh/versions/0.3.1/bin")
	if err := os.MkdirAll(half, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(half, "dsh"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	af.mustRun(t, ActionDSHUpdate, ActionParams{})
	if calls := af.readHome(t, ".npm-calls"); !strings.Contains(calls, "install") {
		t.Fatalf("the half copy was used: %s", calls)
	}
}

// A new version whose web UI does not come up is taken back by itself, and
// "Update everything" leaves that version alone from then on.
func TestDSHUpdateGoesBackWhenTheWebUIDoesNotStart(t *testing.T) {
	af := newDSHVersionsFixture(t)
	af.put(t, ".web-broken", "0.3.1")
	job := af.run(t, ActionDSHUpdate, ActionParams{})
	if job.OK || !strings.Contains(job.Error, "0.3.1 did not start") || !strings.Contains(job.Error, "0.3.0 runs again") {
		t.Fatalf("ok=%v error %q\n%s", job.OK, job.Error, strings.Join(job.Lines, "\n"))
	}
	if _, use := af.versions(t); use != "0.3.0" {
		t.Fatalf("in use %q", use)
	}
	v, _ := af.svc.Get(af.machineID)
	if v.Status.DSHVersion != "0.3.0" || v.Status.DSHService != "active" {
		t.Fatalf("status %+v", v.Status)
	}
	if got := af.stored(t).DSHSkipVersion; got != "0.3.1" {
		t.Fatalf("skipped version %q", got)
	}
}

// Going back is one button. The version gone back from is remembered until the
// owner updates by hand.
func TestDSHRollback(t *testing.T) {
	af := newDSHVersionsFixture(t)
	if job := af.run(t, ActionDSHRollback, ActionParams{}); job.OK || !strings.Contains(job.Error, "no older version") {
		t.Fatalf("went back without an older copy: ok=%v %q", job.OK, job.Error)
	}
	af.mustRun(t, ActionDSHUpdate, ActionParams{})
	af.put(t, ".dsh-test-calls", "")
	job := af.mustRun(t, ActionDSHRollback, ActionParams{})
	if all, use := af.versions(t); all != "0.3.0 0.3.1" || use != "0.3.0" {
		t.Fatalf("copies %q, in use %q", all, use)
	}
	if calls := af.readHome(t, ".dsh-test-calls"); !strings.Contains(calls, "restart") {
		t.Fatalf("the web UI still runs the newer version: %s\n%s", calls, strings.Join(job.Lines, "\n"))
	}
	v, _ := af.svc.Get(af.machineID)
	if v.Status.DSHVersion != "0.3.0" || v.Status.DSHPrevious != "0.3.1" || af.stored(t).DSHSkipVersion != "0.3.1" {
		t.Fatalf("version %q, other %q, skipped %q", v.Status.DSHVersion, v.Status.DSHPrevious, af.stored(t).DSHSkipVersion)
	}
	af.put(t, ".npm-calls", "")
	af.mustRun(t, ActionDSHUpdate, ActionParams{})
	if _, use := af.versions(t); use != "0.3.1" || af.stored(t).DSHSkipVersion != "" {
		t.Fatalf("in use %q, skipped %q", use, af.stored(t).DSHSkipVersion)
	}
	if calls := af.readHome(t, ".npm-calls"); strings.Contains(calls, "install") {
		t.Fatalf("the copy was there, but installed again: %s", calls)
	}
}

// What the PC answers as "newest version" goes into paths and commands.
func TestDSHUpdateRefusesAnOddVersion(t *testing.T) {
	af := newDSHVersionsFixture(t)
	for _, v := range []string{"", "../../x", "1.0.0; touch pwned", "-rf"} {
		af.latest(t, v)
		if job := af.run(t, ActionDSHUpdate, ActionParams{}); job.OK {
			t.Errorf("accepted %q", v)
		}
		if got := af.readHome(t, ".local/share/goproxy/dsh/npm/lib/node_modules/@deepseek-ai/dsh/package.json"); !strings.Contains(got, `"0.3.0"`) {
			t.Fatalf("after %q the PC has %s", v, got)
		}
	}
}
