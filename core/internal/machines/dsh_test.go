package machines

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/users"
)

const testDSHLink = "http://127.0.0.1:3080/?token=tok-TEST-0123456789"

// writeFakeDSHTools puts fake systemctl and loginctl on the PC. The fake
// systemctl "starts" the web UI by printing dsh's login line for the address
// in the unit file, as dsh does.
func writeFakeDSHTools(t *testing.T, bin string) {
	t.Helper()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("systemctl", `#!/bin/sh
U="$HOME/.config/systemd/user/goproxy-dsh.service"
M="$HOME/.dsh-test-active"
echo "systemctl $*" >> "$HOME/.dsh-test-calls"
case "$*" in
  *restart*)
    L=$(sed -n 's/.*goproxy-dsh-listen: \([^ ]*\).*/\1/p' "$U")
    mkdir -p "$HOME/.local/share/goproxy/dsh"
    printf 'dsh web: listening\ndsh web: http://%s/?token=tok-TEST-0123456789\n' "$L" > "$HOME/.local/share/goproxy/dsh/web.log"
    : > "$M" ;;
  *is-active*) if [ -f "$M" ]; then echo active; else echo inactive; exit 3; fi ;;
  *disable*) rm -f "$M" ;;
esac
exit 0
`)
	write("loginctl", "#!/bin/sh\necho yes\n")
}

// writeFakeDSHInstall makes the PC look like GoProxy's dsh copy is there.
func writeFakeDSHInstall(t *testing.T, home, version string) {
	t.Helper()
	d := filepath.Join(home, ".local/share/goproxy/dsh")
	pkg := filepath.Join(d, "npm/lib/node_modules/@deepseek-ai/dsh")
	for _, dir := range []string{filepath.Join(d, "npm/bin"), filepath.Join(d, "node/bin"), pkg} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(d, "npm/bin/dsh"):   "#!/bin/sh\nexit 0\n",
		filepath.Join(d, "node/bin/node"): "#!/bin/sh\necho v24.24.0\n",
		filepath.Join(pkg, "package.json"): `{
  "name": "@deepseek-ai/dsh",
  "version": "` + version + `"
}
`,
	}
	for p, body := range files {
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// newDSHFixture is the action fixture with dsh's GoProxy side wired.
func newDSHFixture(t *testing.T) *actFixture {
	t.Helper()
	af := newActFixture(t)
	d := af.svc.opencodeDeps()
	d.DSHModels = func(context.Context, string) []console.Model {
		return []console.Model{
			{ID: "deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", Context: 1000000, Vision: true, Efforts: []string{"high", "max"}},
			{ID: "glm-5.1", Name: "GLM 5.1", Context: 200000},
		}
	}
	af.svc.SetOpencodeDeps(d)
	writeFakeDSHTools(t, af.srv.Bin)
	old := dshLoginWait
	dshLoginWait = 5 * time.Second
	t.Cleanup(func() { dshLoginWait = old })
	return af
}

func (af *actFixture) home(rel string) string { return filepath.Join(af.srv.Home, rel) }

func (af *actFixture) readHome(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(af.home(rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func (af *actFixture) dshUser(t *testing.T) users.User {
	t.Helper()
	m, _ := af.svc.find(af.machineID)
	u, ok := af.users.Get(m.DSHUserID)
	if !ok {
		t.Fatalf("no dsh user (DSHUserID %q)", m.DSHUserID)
	}
	return u
}

var envKeyRe = regexp.MustCompile(`(?m)^GOPROXY_API_KEY=([0-9a-f]+)$`)

// Setup on a PC that has dsh: the key goes to ~/.dsh/.env (other lines kept),
// GoProxy's provider and default to the home patch (the owner's entries
// kept), the web UI service starts, and the PC counts as connected.
func TestDSHSetupConnectsAndStartsWebUI(t *testing.T) {
	af := newDSHFixture(t)
	writeFakeDSHInstall(t, af.srv.Home, "0.3.0-rc.4")
	if err := os.MkdirAll(af.home(".dsh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(af.home(".dsh/.env"), []byte("OTHER_KEY=keep-me\nGOPROXY_API_KEY=old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(af.home(".dsh/cordis.patch.yml"), []byte("- id: ui-theme\n  config:\n    theme: dark\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	job := af.run(t, ActionDSHSetup, ActionParams{})
	if !job.OK {
		t.Fatalf("setup failed: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	out := strings.Join(job.Lines, "\n")
	for _, want := range []string{"Step 1 of 4: DeepSeek Harness 0.3.0-rc.4 is already installed", "Step 4 of 4", "Ready"} {
		if !strings.Contains(out, want) {
			t.Fatalf("job lines miss %q:\n%s", want, out)
		}
	}

	env := af.readHome(t, ".dsh/.env")
	if !strings.Contains(env, "OTHER_KEY=keep-me\n") {
		t.Fatalf("owner's .env line lost:\n%s", env)
	}
	keys := envKeyRe.FindAllStringSubmatch(env, -1)
	if len(keys) != 1 {
		t.Fatalf("want one GoProxy key line:\n%s", env)
	}
	u := af.dshUser(t)
	sum := sha256.Sum256([]byte(keys[0][1]))
	if hex.EncodeToString(sum[:]) != u.TokenHash || u.Name != "dsh on "+testMachineName(af) {
		t.Fatalf("the key is not the dsh user's (user %q)", u.Name)
	}
	if strings.Contains(out, keys[0][1]) || strings.Contains(out, "tok-TEST") {
		t.Fatal("a key or the login token reached the job lines")
	}
	if fi, _ := os.Stat(af.home(".dsh/.env")); fi.Mode().Perm() != 0o600 {
		t.Fatalf(".env mode %v", fi.Mode().Perm())
	}

	patch := af.readHome(t, ".dsh/cordis.patch.yml")
	for _, want := range []string{"theme: dark", "baseURL: http://192.168.1.10:4880/v1", "apiKeyEnv: GOPROXY_API_KEY",
		"provider: goproxy", "model: deepseek-v4.1-flash", "reasoningEffort: max", "- image"} {
		if !strings.Contains(patch, want) {
			t.Fatalf("patch misses %q:\n%s", want, patch)
		}
	}
	// dsh was installed without GoProxy's wrapper (by hand, or an older
	// GoProxy): setup adds it, so "dsh" works in a terminal.
	if w := af.readHome(t, ".local/bin/dsh"); !strings.Contains(w, "Written by GoProxy (Remote PCs)") {
		t.Fatalf("wrapper:\n%s", w)
	}
	unit := af.readHome(t, ".config/systemd/user/goproxy-dsh.service")
	if !strings.Contains(unit, "--profile web --no-open --host 127.0.0.1 --port 3080") || !strings.Contains(unit, "goproxy-dsh-listen: 127.0.0.1:3080") {
		t.Fatalf("unit:\n%s", unit)
	}

	st := af.svc.Check(context.Background(), af.machineID)
	if !st.DSHConnected || st.DSHVersion != "0.3.0-rc.4" || st.DSHNode != "24.24.0" || st.DSHService != "active" || st.DSHListen != "127.0.0.1:3080" {
		t.Fatalf("status: %+v", st)
	}

	// Again: the key that works is kept.
	job = af.run(t, ActionDSHSetup, ActionParams{})
	if !job.OK || !strings.Contains(strings.Join(job.Lines, "\n"), "DSH already has its GoProxy key") {
		t.Fatalf("second setup: ok=%v %s\n%s", job.OK, job.Error, strings.Join(job.Lines, "\n"))
	}
	if af.dshUser(t).TokenHash != u.TokenHash {
		t.Fatal("a working key was replaced")
	}

	link, err := af.svc.DSHLoginLink(context.Background(), af.machineID)
	if err != nil || link != testDSHLink {
		t.Fatalf("login link %q, %v", link, err)
	}
}

func testMachineName(af *actFixture) string {
	m, _ := af.svc.find(af.machineID)
	return m.Name
}

// Disconnect takes out only GoProxy's parts and revokes the key.
func TestDSHDisconnect(t *testing.T) {
	af := newDSHFixture(t)
	writeFakeDSHInstall(t, af.srv.Home, "0.3.0-rc.4")
	if err := os.MkdirAll(af.home(".dsh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(af.home(".dsh/.env"), []byte("OTHER_KEY=keep-me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(af.home(".dsh/cordis.patch.yml"), []byte("- id: ui-theme\n  config:\n    theme: dark\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if job := af.run(t, ActionDSHSetup, ActionParams{}); !job.OK {
		t.Fatalf("setup: %s", job.Error)
	}
	before := af.dshUser(t).TokenHash

	job := af.run(t, ActionDSHDisconnect, ActionParams{})
	if !job.OK {
		t.Fatalf("disconnect: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	env := af.readHome(t, ".dsh/.env")
	if env != "OTHER_KEY=keep-me\n" {
		t.Fatalf(".env after disconnect:\n%s", env)
	}
	patch := af.readHome(t, ".dsh/cordis.patch.yml")
	if strings.Contains(patch, "goproxy") || !strings.Contains(patch, "theme: dark") {
		t.Fatalf("patch after disconnect:\n%s", patch)
	}
	if _, err := os.Stat(af.home(".config/systemd/user/goproxy-dsh.service")); !os.IsNotExist(err) {
		t.Fatalf("unit still there: %v", err)
	}
	if af.dshUser(t).TokenHash == before {
		t.Fatal("the old key still works")
	}
	if _, err := af.svc.DSHLoginLink(context.Background(), af.machineID); err == nil {
		t.Fatal("a login link without a running web UI")
	}
}

// Restart applies a new port and "this PC only".
func TestDSHRestartAppliesPort(t *testing.T) {
	af := newDSHFixture(t)
	writeFakeDSHInstall(t, af.srv.Home, "0.3.0-rc.4")
	on := true
	job := af.run(t, ActionDSHRestart, ActionParams{Port: 3999, LocalOnly: &on})
	if !job.OK {
		t.Fatalf("restart: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	if unit := af.readHome(t, ".config/systemd/user/goproxy-dsh.service"); !strings.Contains(unit, "--host 127.0.0.1 --port 3999") {
		t.Fatalf("unit:\n%s", unit)
	}
	if m, _ := af.svc.find(af.machineID); m.DSHPort != 3999 || !m.DSHLocalOnly {
		t.Fatalf("stored: port %d localOnly %v", m.DSHPort, m.DSHLocalOnly)
	}
}

// Without dsh, Restart and Update say so instead of failing somewhere else.
func TestDSHActionsNeedInstall(t *testing.T) {
	af := newDSHFixture(t)
	for _, a := range []Action{ActionDSHRestart, ActionDSHUpdate} {
		if job := af.run(t, a, ActionParams{}); job.OK || job.Error != dshMissingText {
			t.Fatalf("%s: ok=%v error %q", a, job.OK, job.Error)
		}
	}
}

// buildFakeNodeTarball returns a node-vX-linux-x64.tar.gz whose npm "installs"
// dsh into the --prefix it is given.
func buildFakeNodeTarball(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name, body string, mode int64) {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	add("node-v24.99.0-linux-x64/bin/node", "#!/bin/sh\necho v24.99.0\n", 0o755)
	add("node-v24.99.0-linux-x64/bin/npm", `#!/bin/sh
[ "$1" = view ] && { echo 0.3.1; exit 0; }
P=
while [ $# -gt 0 ]; do [ "$1" = --prefix ] && P=$2; shift; done
mkdir -p "$P/bin" "$P/lib/node_modules/@deepseek-ai/dsh"
printf '#!/bin/sh\nexit 0\n' > "$P/bin/dsh"; chmod 755 "$P/bin/dsh"
printf '{\n  "version": "0.3.1"\n}\n' > "$P/lib/node_modules/@deepseek-ai/dsh/package.json"
`, 0o755)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// writeFakeCurl serves nodejs.org's SHASUMS256.txt and the tarball. sum is
// the checksum it advertises.
func writeFakeCurl(t *testing.T, bin, files, sum string) {
	t.Helper()
	sums := sum + "  node-v24.99.0-linux-x64.tar.gz\n" + strings.Repeat("0", 64) + "  node-v24.99.0-darwin-arm64.tar.gz\n"
	if err := os.WriteFile(filepath.Join(files, "SHASUMS256.txt"), []byte(sums), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
F='` + files + `'
O=; U=
while [ $# -gt 0 ]; do case "$1" in -o) O=$2; shift;; http*) U=$1;; esac; shift; done
case "$U" in
  */SHASUMS256.txt) cat "$F/SHASUMS256.txt" ;;
  */node-v24.99.0-linux-x64.tar.gz) cp "$F/node.tar.gz" "$O" ;;
  *) exit 22 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Setup on a PC without dsh installs Node (checksum checked) and dsh, and
// writes the ~/.local/bin/dsh wrapper. A wrong checksum stops before anything
// is unpacked.
func TestDSHSetupInstalls(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("the fake nodejs.org serves linux-x64 only")
	}
	af := newDSHFixture(t)
	files := t.TempDir()
	tarball := buildFakeNodeTarball(t)
	if err := os.WriteFile(filepath.Join(files, "node.tar.gz"), tarball, 0o644); err != nil {
		t.Fatal(err)
	}

	writeFakeCurl(t, af.srv.Bin, files, strings.Repeat("f", 64))
	job := af.run(t, ActionDSHSetup, ActionParams{})
	if job.OK || !strings.Contains(strings.Join(job.Lines, "\n"), "does not match the checksum") {
		t.Fatalf("a bad checksum was accepted: ok=%v\n%s", job.OK, strings.Join(job.Lines, "\n"))
	}
	if _, err := os.Stat(af.home(".local/share/goproxy/dsh/node")); !os.IsNotExist(err) {
		t.Fatal("Node was unpacked despite the bad checksum")
	}

	sum := sha256.Sum256(tarball)
	writeFakeCurl(t, af.srv.Bin, files, hex.EncodeToString(sum[:]))
	job = af.run(t, ActionDSHSetup, ActionParams{})
	if !job.OK {
		t.Fatalf("setup: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	out := strings.Join(job.Lines, "\n")
	for _, want := range []string{"Step 1 of 4: installing Node 24", "Downloading Node 24.99.0", "DeepSeek Harness 0.3.1 is installed", "Ready"} {
		if !strings.Contains(out, want) {
			t.Fatalf("job lines miss %q:\n%s", want, out)
		}
	}
	if w := af.readHome(t, ".local/bin/dsh"); !strings.Contains(w, "Written by GoProxy (Remote PCs)") {
		t.Fatalf("wrapper:\n%s", w)
	}

	// The owner's own ~/.local/bin/dsh is left alone.
	if err := os.WriteFile(af.home(".local/bin/dsh"), []byte("#!/bin/sh\necho mine\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	job = af.run(t, ActionDSHUpdate, ActionParams{})
	if !job.OK || !strings.Contains(strings.Join(job.Lines, "\n"), "is your own program") {
		t.Fatalf("update: ok=%v %s\n%s", job.OK, job.Error, strings.Join(job.Lines, "\n"))
	}
	if w := af.readHome(t, ".local/bin/dsh"); !strings.Contains(w, "echo mine") {
		t.Fatal("the owner's dsh was overwritten")
	}
}

func TestDSHStatusParse(t *testing.T) {
	sha := strings.Repeat("a", 64)
	st := ParseStatus([]byte("dsh_version=0.3.0-rc.4\ndsh_node=24.24.0\ndsh_service=active\ndsh_listen=10.20.30.40:3080\ndsh_key_sha=" + sha + "\n"))
	if st.DSHVersion != "0.3.0-rc.4" || st.DSHNode != "24.24.0" || st.DSHService != "active" || st.DSHListen != "10.20.30.40:3080" || st.dshKeySHA != sha {
		t.Fatalf("%+v", st)
	}
	bad := ParseStatus([]byte("dsh_version=$(rm -rf)\ndsh_service=weird\ndsh_listen=nope\ndsh_key_sha=short\n"))
	if bad.DSHVersion != "" || bad.DSHService != "inactive" || bad.DSHListen != "" || bad.dshKeySHA != "" {
		t.Fatalf("unchecked values kept: %+v", bad)
	}
}

// The service file only takes checked values.
func TestDSHServiceScriptRefusesBadInput(t *testing.T) {
	if _, err := dshServiceScript(dshListen{Host: "0.0.0.0; rm -rf ~", Port: 3080}, ""); err == nil {
		t.Fatal("a non-IP host was accepted")
	}
	if _, err := dshServiceScript(dshListen{Host: "10.20.30.40", Port: 3080}, "pc'name"); err == nil {
		t.Fatal("a bad host name was accepted")
	}
	s, err := dshServiceScript(dshListen{Host: "10.20.30.40", Port: 3080}, "pc1.local")
	if err != nil || !strings.Contains(s, "--trusted-host pc1.local") || !strings.Contains(s, "2&gt;&amp;1") {
		t.Fatalf("err %v; script misses the trusted host or the escaped plist command", err)
	}
	if _, err := dshKeyScript("abc'; rm -rf ~"); err == nil {
		t.Fatal("a non-hex key was accepted")
	}
}

func TestDSHProviderAndDefault(t *testing.T) {
	models := []console.Model{
		{ID: "glm-5.1", Context: 200000},
		{ID: "deepseek-v4.1-flash", Name: "DeepSeek V4.1 Flash", Context: 1000000, Vision: true, Efforts: []string{"high"}},
	}
	models[1].Output = 65536
	p := dshProviderFor("http://h:4880/v1", models, 600)
	if p.Models[0].ReasoningEfforts != nil || p.Models[1].ReasoningEfforts["high"] != "high" || len(p.Models[1].Input) != 2 ||
		p.Compat.SupportsReasoningEffort == nil || *p.Compat.SupportsDeveloperRole || *p.Compat.SupportsStore {
		t.Fatalf("%+v", p)
	}
	// The real output limit, and the PC's wait for the first answer.
	if p.Models[1].MaxTokens != 65536 || p.Models[0].MaxTokens != 0 || p.TimeoutMs != 600000 {
		t.Fatalf("maxTokens %d/%d, timeoutMs %d", p.Models[0].MaxTokens, p.Models[1].MaxTokens, p.TimeoutMs)
	}
	if d := dshDefaultFor("", models); d.Model != DefaultOpencodeModel || d.ReasoningEffort != "high" {
		t.Fatalf("default %+v", d)
	}
	if d := dshDefaultFor("glm-5.1", models); d.Model != "glm-5.1" || d.ReasoningEffort != "" {
		t.Fatalf("chosen default %+v", d)
	}
	if d := dshDefaultFor("gone", models[:1]); d.Model != "glm-5.1" {
		t.Fatalf("fallback default %+v", d)
	}
}

// Saving the PC's Models (list and default) also updates a connected dsh,
// without a restart: dsh reads its home patch on the next request.
func TestDSHFollowsSavedModels(t *testing.T) {
	af := newDSHFixture(t)
	writeFakeDSHInstall(t, af.srv.Home, "0.3.0-rc.4")
	if job := af.run(t, ActionDSHSetup, ActionParams{}); !job.OK {
		t.Fatalf("setup: %s", job.Error)
	}
	if err := af.svc.updateMachine(af.machineID, func(m *config.Machine) {
		m.Models, m.ModelsSet, m.DefaultModel = []string{"glm-5.1"}, true, "glm-5.1"
	}); err != nil {
		t.Fatal(err)
	}
	job := af.run(t, ActionModels, ActionParams{})
	if !job.OK || !strings.Contains(strings.Join(job.Lines, "\n"), "the default is glm-5.1") {
		t.Fatalf("models: ok=%v %s\n%s", job.OK, job.Error, strings.Join(job.Lines, "\n"))
	}
	if patch := af.readHome(t, ".dsh/cordis.patch.yml"); !strings.Contains(patch, "model: glm-5.1") {
		t.Fatalf("dsh default not changed:\n%s", patch)
	}
}

// setUpDSH runs a working setup on the fixture's PC.
func setUpDSH(t *testing.T, af *actFixture) users.User {
	t.Helper()
	writeFakeDSHInstall(t, af.srv.Home, "0.3.0-rc.4")
	if job := af.run(t, ActionDSHSetup, ActionParams{}); !job.OK {
		t.Fatalf("setup: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	return af.dshUser(t)
}

// Review 1: the key stops working even when the PC's files cannot be
// cleaned up, and when the PC is removed from GoProxy.
func TestDSHDisconnectRevokesEvenWhenThePCFails(t *testing.T) {
	af := newDSHFixture(t)
	before := setUpDSH(t, af).TokenHash
	if err := os.WriteFile(af.home(".dsh/cordis.patch.yml"), []byte("theme: dark\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if job := af.run(t, ActionDSHDisconnect, ActionParams{}); job.OK {
		t.Fatal("disconnect with a broken settings file reported success")
	}
	if af.dshUser(t).TokenHash == before {
		t.Fatal("the key still works after a failed disconnect")
	}
}

func TestDSHRemovePCRevokesKey(t *testing.T) {
	af := newDSHFixture(t)
	u := setUpDSH(t, af)
	if err := af.svc.Remove(context.Background(), af.machineID, false); err != nil {
		t.Fatal(err)
	}
	if got, _ := af.users.Get(u.ID); got.TokenHash == u.TokenHash {
		t.Fatal("removing the PC left its DSH key working")
	}
}

// Review 2: a user another PC uses is never taken over, even when the names
// match (PC names need not be unique, and user names do not follow renames).
func TestDSHUserNotSharedBetweenPCs(t *testing.T) {
	af := newDSHFixture(t)
	name := testMachineName(af)
	other, _, err := af.users.Create("dsh on "+name, true, 0, 0, 0, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := af.svc.live.Update(func(c *config.Config) error {
		c.Machines = append(c.Machines, config.Machine{ID: "other-pc", Name: name, Host: "192.168.1.99", Port: 22, User: "x", DSHUserID: other.ID})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	u := setUpDSH(t, af)
	if u.ID == other.ID {
		t.Fatal("setup took over the other PC's DSH user")
	}
	if got, _ := af.users.Get(other.ID); got.TokenHash != other.TokenHash {
		t.Fatal("setup changed the other PC's key")
	}
}

// A PC added now starts as "this PC only", and a restart without localOnly
// keeps it.
func TestDSHNewPCStaysLocalOnly(t *testing.T) {
	af := newDSHFixture(t)
	writeFakeDSHInstall(t, af.srv.Home, "0.3.0-rc.4")
	if m, _ := af.svc.find(af.machineID); !m.DSHLocalOnly {
		t.Fatal("a PC added now is not local-only")
	}
	if job := af.run(t, ActionDSHSetup, ActionParams{}); !job.OK {
		t.Fatalf("setup: %s", job.Error)
	}
	if job := af.run(t, ActionDSHRestart, ActionParams{}); !job.OK {
		t.Fatalf("restart: %s", job.Error)
	}
	if m, _ := af.svc.find(af.machineID); !m.DSHLocalOnly {
		t.Fatal("a restart without localOnly moved the web UI to the network")
	}
	unit := af.readHome(t, ".config/systemd/user/goproxy-dsh.service")
	if !strings.Contains(unit, "--host 127.0.0.1 --port 3080") {
		t.Fatalf("unit is not local-only:\n%s", unit)
	}
}

// A PC from before the local-only default (no dshLocalOnly in config.json)
// stays reachable on the network through every action: the phone app opens
// its DSH there. Only the owner's own choice changes it.
func TestDSHExistingPCStaysOnTheNetwork(t *testing.T) {
	af := newDSHFixture(t)
	if _, err := af.svc.live.Update(func(c *config.Config) error {
		c.Machines[0].DSHLocalOnly = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	setUpDSH(t, af)
	for _, a := range []Action{ActionDSHRestart, ActionModels, ActionHeaderTimeout} {
		if job := af.run(t, a, ActionParams{}); !job.OK {
			t.Fatalf("%s: %s", a, job.Error)
		}
		if m, _ := af.svc.find(af.machineID); m.DSHLocalOnly {
			t.Fatalf("%s made an existing PC local-only", a)
		}
	}
	local := true
	if job := af.run(t, ActionDSHRestart, ActionParams{LocalOnly: &local}); !job.OK {
		t.Fatalf("restart: %s", job.Error)
	}
	if m, _ := af.svc.find(af.machineID); !m.DSHLocalOnly {
		t.Fatal("the owner's choice was not stored")
	}
}

func TestDSHListenFollowsThePC(t *testing.T) {
	pcIP := net.ParseIP("192.168.1.50")
	if got := dshListenFor(config.Machine{DSHLocalOnly: true}, pcIP); got.String() != "127.0.0.1:3080" {
		t.Fatalf("local-only listen = %s, want 127.0.0.1:3080", got)
	}
	if got := dshListenFor(config.Machine{}, pcIP); got.String() != "192.168.1.50:3080" {
		t.Fatalf("listen of a PC without the setting = %s, want 192.168.1.50:3080", got)
	}
}

// Review 5: an unreadable settings file stops setup instead of being
// replaced by a new one.
func TestDSHSetupRefusesUnreadablePatch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	af := newDSHFixture(t)
	writeFakeDSHInstall(t, af.srv.Home, "0.3.0-rc.4")
	if err := os.MkdirAll(af.home(".dsh"), 0o700); err != nil {
		t.Fatal(err)
	}
	p := af.home(".dsh/cordis.patch.yml")
	if err := os.WriteFile(p, []byte("- id: ui-theme\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
	if job := af.run(t, ActionDSHSetup, ActionParams{}); job.OK {
		t.Fatal("setup replaced a settings file it could not read")
	}
	_ = os.Chmod(p, 0o600)
	if b, _ := os.ReadFile(p); string(b) != "- id: ui-theme\n" {
		t.Fatalf("the owner's file changed:\n%s", b)
	}
}

// Review 6: a broken DSH settings file does not stop the Models save for
// opencode; it is reported in the job.
func TestDSHBrokenPatchDoesNotBlockModels(t *testing.T) {
	af := newDSHFixture(t)
	setUpDSH(t, af)
	if err := os.WriteFile(af.home(".dsh/cordis.patch.yml"), []byte("theme: dark\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	job := af.run(t, ActionModels, ActionParams{})
	if !job.OK || !strings.Contains(strings.Join(job.Lines, "\n"), "DSH:") {
		t.Fatalf("models: ok=%v %s\n%s", job.OK, job.Error, strings.Join(job.Lines, "\n"))
	}
}

// Review 8: a login link for another address than the web UI's is refused.
func TestDSHLoginLinkMustMatchListen(t *testing.T) {
	af := newDSHFixture(t)
	setUpDSH(t, af)
	if err := os.WriteFile(af.home(".local/share/goproxy/dsh/web.log"), []byte("dsh web: http://10.9.9.9:3080/?token=abc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if link, err := af.svc.DSHLoginLink(context.Background(), af.machineID); err == nil {
		t.Fatalf("accepted %q", link)
	}
}

// Review 7: on macOS the old agent must be gone before it is loaded again.
func TestDSHServiceScriptWaitsForLaunchdBootout(t *testing.T) {
	s, err := dshServiceScript(dshListen{Host: "10.20.30.40", Port: 3080}, "")
	if err != nil {
		t.Fatal(err)
	}
	boot, wait, load := strings.Index(s, "launchctl bootout"), strings.Index(s, "while launchctl print"), strings.Index(s, "launchctl bootstrap")
	if boot < 0 || wait < boot || load < wait {
		t.Fatal("no wait between bootout and bootstrap")
	}
}

// GoProxy reaches the web UI over its SSH connection to the PC (Open DSH
// through GoProxy), at the address the PC's status names.
func TestDSHDialThroughSSH(t *testing.T) {
	af := newDSHFixture(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("hello from the web UI"))
			_ = c.Close()
		}
	}()
	af.svc.mu.Lock()
	af.svc.status[af.machineID] = Status{Online: true, DSHListen: ln.Addr().String()}
	af.svc.mu.Unlock()
	target, err := af.svc.DSHTarget(context.Background(), af.machineID)
	if err != nil || target != ln.Addr().String() {
		t.Fatalf("target %q, %v", target, err)
	}
	for i := 0; i < 2; i++ { // the second dial reuses the SSH connection
		conn, err := af.svc.DSHDial(context.Background(), af.machineID, target)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		b, _ := io.ReadAll(conn)
		_ = conn.Close()
		if string(b) != "hello from the web UI" {
			t.Fatalf("read %q", b)
		}
	}
	af.svc.CloseDSHTunnel(af.machineID)
	if _, err := af.svc.DSHDial(context.Background(), af.machineID, target); err != nil {
		t.Fatalf("dial after close: %v", err)
	}
}

// Saving the PC's wait for the first answer reaches a connected dsh.
func TestDSHFollowsHeaderTimeout(t *testing.T) {
	af := newDSHFixture(t)
	setUpDSH(t, af)
	if err := af.svc.updateMachine(af.machineID, func(m *config.Machine) { m.HeaderTimeoutSec = 900 }); err != nil {
		t.Fatal(err)
	}
	if job := af.run(t, ActionHeaderTimeout, ActionParams{}); !job.OK {
		t.Fatalf("header timeout: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	if patch := af.readHome(t, ".dsh/cordis.patch.yml"); !strings.Contains(patch, "timeoutMs: 900000") || !strings.Contains(patch, "supportsStore: false") {
		t.Fatalf("patch:\n%s", patch)
	}
}

// With an MCP key, setup gives dsh GoProxy's Remote PCs server: the key only
// in ~/.dsh/.env, the server in dsh's MCP manager with a credential
// reference. An empty choice takes both away; Disconnect too.
func TestDSHSetupGivesMCPAccess(t *testing.T) {
	af := newDSHFixture(t)
	writeFakeDSHInstall(t, af.srv.Home, "0.3.0-rc.4")
	const key = "gpm_TESTkey-0123456789abcdefABCDEF_xyz"
	job := af.run(t, ActionDSHSetup, ActionParams{MCPKey: key})
	if !job.OK {
		t.Fatalf("setup: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	if strings.Contains(strings.Join(job.Lines, "\n"), key) {
		t.Fatal("the MCP key reached the job lines")
	}
	env := af.readHome(t, ".dsh/.env")
	if !strings.Contains(env, "GOPROXY_MCP_KEY="+key+"\n") || !envKeyRe.MatchString(env) {
		t.Fatalf(".env:\n%s", env)
	}
	patch := af.readHome(t, ".dsh/cordis.patch.yml")
	for _, want := range []string{"id: mcp-manager", "goproxy-pcs:", "url: http://192.168.1.10:4880/mcp", "Authorization: Bearer ${credential:GOPROXY_MCP_KEY}", "enabled: true"} {
		if !strings.Contains(patch, want) {
			t.Fatalf("patch misses %q:\n%s", want, patch)
		}
	}
	if strings.Contains(patch, key) {
		t.Fatal("the MCP key is in the settings file")
	}

	if job := af.run(t, ActionDSHSetup, ActionParams{MCPRemove: true}); !job.OK {
		t.Fatalf("setup without MCP: %s", job.Error)
	}
	if env := af.readHome(t, ".dsh/.env"); strings.Contains(env, "GOPROXY_MCP_KEY") {
		t.Fatalf("MCP key left:\n%s", env)
	}
	if patch := af.readHome(t, ".dsh/cordis.patch.yml"); strings.Contains(patch, "goproxy-pcs") {
		t.Fatalf("MCP server left:\n%s", patch)
	}

	if job := af.run(t, ActionDSHSetup, ActionParams{MCPKey: key}); !job.OK {
		t.Fatalf("setup again: %s", job.Error)
	}
	if job := af.run(t, ActionDSHDisconnect, ActionParams{}); !job.OK {
		t.Fatalf("disconnect: %s", job.Error)
	}
	if env := af.readHome(t, ".dsh/.env"); strings.Contains(env, "GOPROXY_") {
		t.Fatalf("keys left after disconnect:\n%s", env)
	}
	if patch := af.readHome(t, ".dsh/cordis.patch.yml"); strings.Contains(patch, "goproxy") {
		t.Fatalf("GoProxy entries left after disconnect:\n%s", patch)
	}
}

// An unused tunnel closes by itself; one with an open connection stays.
func TestDSHTunnelClosesWhenIdle(t *testing.T) {
	af := newDSHFixture(t)
	oldIdle, oldSweep := dshTunnelIdle, dshTunnelSweep
	dshTunnelIdle, dshTunnelSweep = 50*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { dshTunnelIdle, dshTunnelSweep = oldIdle, oldSweep })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, c) }()
		}
	}()
	conn, err := af.svc.DSHDial(context.Background(), af.machineID, ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	tun := af.svc.tunnel(af.machineID)
	time.Sleep(200 * time.Millisecond)
	tun.mu.Lock()
	open := tun.c != nil
	tun.mu.Unlock()
	if !open {
		t.Fatal("the tunnel closed under an open connection")
	}
	_ = conn.Close()
	deadline := time.Now().Add(3 * time.Second)
	for {
		tun.mu.Lock()
		closed := tun.c == nil
		tun.mu.Unlock()
		if closed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the idle tunnel stayed open")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Setup writes GoProxy's quota plugin to the PC and turns it on with the
// absolute path of its index.js; Disconnect takes both away.
func TestDSHSetupInstallsQuotaPlugin(t *testing.T) {
	af := newDSHFixture(t)
	setUpDSH(t, af)
	for _, name := range dshPluginFiles {
		want, _ := dshPluginFS.ReadFile("dshplugin/" + name)
		if got := af.readHome(t, dshPluginDir+"/"+name); got != string(want) {
			t.Fatalf("%s on the PC differs from GoProxy's", name)
		}
	}
	patch := af.readHome(t, ".dsh/cordis.patch.yml")
	if !strings.Contains(patch, "id: goproxy-dsh-quota") || !strings.Contains(patch, "name: "+af.srv.Home+"/"+dshPluginDir+"/index.js") {
		t.Fatalf("plugin row:\n%s", patch)
	}
	if job := af.run(t, ActionDSHDisconnect, ActionParams{}); !job.OK {
		t.Fatalf("disconnect: %s", job.Error)
	}
	if patch := af.readHome(t, ".dsh/cordis.patch.yml"); strings.Contains(patch, "goproxy-dsh-quota") {
		t.Fatalf("plugin row left:\n%s", patch)
	}
	if _, err := os.Stat(af.home(dshPluginDir)); !os.IsNotExist(err) {
		t.Fatalf("plugin folder left: %v", err)
	}
}

// DSH's own web-profile patch is applied after GoProxy's home patch: a
// provider named goproxy there replaces GoProxy's, and DSH then never reaches
// GoProxy (found on the owner's PC: an older Anthropic-wire provider read its
// key from a variable the service does not have). The check and Set up DSH
// say so; GoProxy never edits that file.
func TestDSHWebProfileOverride(t *testing.T) {
	af := newDSHFixture(t)
	setUpDSH(t, af)
	profile := af.home(".dsh/profiles/web/cordis.patch.yml")
	if err := os.MkdirAll(filepath.Dir(profile), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(profile, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func() bool {
		t.Helper()
		return af.svc.Check(context.Background(), af.machineID).DSHOverridden
	}
	if check() {
		t.Fatal("overridden without a profile patch")
	}
	override := "# old test setup\n- id: llm-pi-ai\n  config:\n    providers:\n      # same name as GoProxy's\n      goproxy:\n        api: anthropic-messages\n        apiKeyEnv: OTHER_KEY\n      iris:\n        api: openai-completions\n"
	write(override)
	if !check() {
		t.Fatal("a goproxy provider in the web profile was not noticed")
	}
	job := af.run(t, ActionDSHSetup, ActionParams{})
	if !job.OK || !strings.Contains(strings.Join(job.Lines, "\n"), "profiles/web/cordis.patch.yml") {
		t.Fatalf("setup did not warn:\n%s", strings.Join(job.Lines, "\n"))
	}
	if got := af.readHome(t, ".dsh/profiles/web/cordis.patch.yml"); got != override {
		t.Fatal("GoProxy changed the owner's profile patch")
	}
	for name, s := range map[string]string{
		"renamed":         strings.Replace(override, "      goproxy:\n", "      goproxy-messages:\n", 1),
		"mcp server":      "- id: mcp-manager\n  config:\n    servers:\n      goproxy-pcs:\n        url: http://h/mcp\n",
		"other section":   "- id: something\n  config:\n    models:\n      goproxy:\n        x: 1\n",
		"after providers": "- id: llm-pi-ai\n  config:\n    providers:\n      iris:\n        api: x\n- id: mcp-manager\n  config:\n    servers:\n      goproxy:\n        url: http://h/mcp\n",
	} {
		write(s)
		if check() {
			t.Errorf("%s: reported as overriding GoProxy's provider", name)
		}
	}
}

// DSH must outlast GoProxy's holds (peak pause up to 12 h, the wait for
// quota): they send only SSE comments, which dsh's reader skips. With the old
// 15 minutes a paused turn failed with "pi-ai stream idle timeout after
// 900000ms". The owner wants at least 10 hours.
func TestDSHWaitsThroughGoProxyHolds(t *testing.T) {
	p := dshProviderFor("http://h:4880/v1", nil, 600)
	// GoProxy's holds send counted keep-alive events, so the idle limit is
	// minutes again (not hours); it still outlasts the 5-minute stall watchdog.
	if p.StreamIdleTimeoutMs < 5*60*1000 || p.StreamIdleTimeoutMs > 30*60*1000 {
		t.Fatalf("streamIdleTimeoutMs %d, want minutes (10 min)", p.StreamIdleTimeoutMs)
	}
	// DSH's limit for a timer (2^31-1 ms).
	if p.StreamIdleTimeoutMs > 2147483647 {
		t.Fatalf("streamIdleTimeoutMs %d is above what DSH accepts", p.StreamIdleTimeoutMs)
	}
}

// Every GoProxy action on a connected DSH brings GoProxy's part up to date:
// the provider settings (here the idle limit of an older GoProxy) and the
// plugin, so no step needs a manual edit.
func TestDSHActionsRefreshGoProxysPart(t *testing.T) {
	af := newDSHFixture(t)
	setUpDSH(t, af)
	actions := []Action{ActionDSHRestart, ActionModels, ActionHeaderTimeout}
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		// Update DSH reinstalls Node: a fake nodejs.org (linux-x64 only).
		files := t.TempDir()
		tarball := buildFakeNodeTarball(t)
		if err := os.WriteFile(filepath.Join(files, "node.tar.gz"), tarball, 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(tarball)
		writeFakeCurl(t, af.srv.Bin, files, hex.EncodeToString(sum[:]))
		actions = append(actions, ActionDSHUpdate)
	}
	want := fmt.Sprintf("streamIdleTimeoutMs: %d", dshStreamIdleMs)
	for _, a := range actions {
		patchPath := af.home(".dsh/cordis.patch.yml")
		old := strings.Replace(af.readHome(t, ".dsh/cordis.patch.yml"), want, "streamIdleTimeoutMs: 900000", 1)
		if err := os.WriteFile(patchPath, []byte(old), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(af.home(dshPluginDir+"/client.js"), []byte("// an older plugin\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if job := af.run(t, a, ActionParams{}); !job.OK {
			t.Fatalf("%s: %s\n%s", a, job.Error, strings.Join(job.Lines, "\n"))
		}
		if got := af.readHome(t, ".dsh/cordis.patch.yml"); !strings.Contains(got, want) {
			t.Errorf("%s left the old idle limit:\n%s", a, got)
		}
		cur, _ := dshPluginFS.ReadFile("dshplugin/client.js")
		if got := af.readHome(t, dshPluginDir+"/client.js"); got != string(cur) {
			t.Errorf("%s left the old plugin", a)
		}
	}
}
