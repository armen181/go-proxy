//go:build !windows

package machines

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/sshx"
	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
	"golang.org/x/crypto/ssh"
)

// mcpFixture is a confirmed PC with GoProxy's key installed.
func mcpFixture(t *testing.T) (*fixture, View) {
	t.Helper()
	ctx := context.Background()
	f := newFixture(t, sshtest.Options{Password: testPassword}, nil)
	v := f.addAndConfirm(t)
	if err := f.svc.InstallKey(ctx, v.ID, testPassword); err != nil {
		t.Fatalf("InstallKey: %v", err)
	}
	return f, v
}

func TestRunCommandQuotingAndStdin(t *testing.T) {
	f, v := mcpFixture(t)
	ctx := context.Background()
	cases := []struct {
		name, cmd, want string
	}{
		{"quotes", `printf '%s\n' "it's" 'a "b"'`, "it's\na \"b\"\n"},
		{"newlines", "printf 'one\ntwo\n'", "one\ntwo\n"},
		{"heredoc", "cat <<'EOF'\nline $(echo no)\nEOF", "line $(echo no)\n"},
		{"command substitution", "echo $(echo nested) `echo back`", "nested back\n"},
		{"backslashes", `printf '%s\n' 'a\b' "c\\d"`, "a\\b\nc\\d\n"},
		{"stdin is empty", "cat; echo done", "done\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := f.svc.RunCommand(ctx, v.ID, testActor, tc.cmd, 10*time.Second)
			if err != nil {
				t.Fatalf("RunCommand: %v", err)
			}
			if res.ExitCode != 0 || res.Stdout != tc.want {
				t.Fatalf("exit %d stdout %q, want %q", res.ExitCode, res.Stdout, tc.want)
			}
		})
	}
}

func TestRunCommandExitCodeAndStderr(t *testing.T) {
	f, v := mcpFixture(t)
	res, err := f.svc.RunCommand(context.Background(), v.ID, testActor, "echo oops >&2; exit 7", 10*time.Second)
	if err != nil {
		t.Fatalf("a failed command is not an error: %v", err)
	}
	if res.ExitCode != 7 || res.Stderr != "oops\n" {
		t.Fatalf("exit %d stderr %q", res.ExitCode, res.Stderr)
	}
}

func TestRunCommandTimeout(t *testing.T) {
	f, v := mcpFixture(t)
	start := time.Now()
	_, err := f.svc.RunCommand(context.Background(), v.ID, testActor, "sleep 30", 300*time.Millisecond)
	if !errors.Is(err, ErrCommandTimeout) {
		t.Fatalf("err = %v, want ErrCommandTimeout", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("timeout did not end the command")
	}
}

func TestRunCommandCallerCancel(t *testing.T) {
	f, v := mcpFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(200 * time.Millisecond); cancel() }()
	_, err := f.svc.RunCommand(ctx, v.ID, testActor, "sleep 30", 30*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestRunCommandOutputLimit(t *testing.T) {
	f, v := mcpFixture(t)
	_, err := f.svc.RunCommand(context.Background(), v.ID, testActor, "head -c 5000000 /dev/zero", 30*time.Second)
	if !errors.Is(err, ErrOutputLimit) {
		t.Fatalf("err = %v, want ErrOutputLimit", err)
	}
}

func TestRunCommandActivityHasNoOutput(t *testing.T) {
	f, v := mcpFixture(t)
	long := "echo SECRET-OUTPUT-MARK # " + strings.Repeat("x", 400)
	if _, err := f.svc.RunCommand(context.Background(), v.ID, Actor{ID: "laptop", Name: "laptop"}, long, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	acts := f.svc.Activity(v.ID)
	var got *Activity
	for i := range acts {
		if acts[i].Action == "Command by laptop" {
			got = &acts[i]
			break
		}
	}
	if got == nil {
		t.Fatal("no command activity")
	}
	if !strings.HasPrefix(long, got.Detail) || len([]rune(got.Detail)) != 300 {
		t.Fatalf("detail has %d characters, want the first 300", len([]rune(got.Detail)))
	}
	if strings.Contains(got.Result, "SECRET") {
		t.Fatalf("result carries output: %q", got.Result)
	}
	if !strings.HasPrefix(got.Result, "exit 0 in") {
		t.Fatalf("result = %q", got.Result)
	}
}

func TestRunCommandRefusesNUL(t *testing.T) {
	f, v := mcpFixture(t)
	if _, err := f.svc.RunCommand(context.Background(), v.ID, Actor{ID: "k", Name: "k"}, "echo a\x00b", time.Second); err == nil {
		t.Fatal("a NUL byte was accepted")
	}
}

func TestRunCommandUnknownMachine(t *testing.T) {
	f := newFixture(t, sshtest.Options{}, nil)
	if _, err := f.svc.RunCommand(context.Background(), "nope", Actor{ID: "k", Name: "k"}, "true", time.Second); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
}

// publicLine returns an authorized_keys line for pub with comment.
func publicLine(t *testing.T, pub ssh.PublicKey, comment string) string {
	t.Helper()
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + " " + comment
}

func ed25519Line(t *testing.T, comment string) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return publicLine(t, sp, comment)
}

func TestParsePublicKeyRefusals(t *testing.T) {
	good := ed25519Line(t, "laptop")
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecPub, _ := ssh.NewPublicKey(&ecPriv.PublicKey)
	rsa2048, _ := rsa.GenerateKey(rand.Reader, 2048)
	rsa2048Pub, _ := ssh.NewPublicKey(&rsa2048.PublicKey)
	rsa3072, _ := rsa.GenerateKey(rand.Reader, 3072)
	rsa3072Pub, _ := ssh.NewPublicKey(&rsa3072.PublicKey)

	_, caPriv, _ := ed25519.GenerateKey(rand.Reader)
	caSigner, _ := ssh.NewSignerFromKey(caPriv)
	edPub, _, _ := ed25519.GenerateKey(rand.Reader)
	edSSH, _ := ssh.NewPublicKey(edPub)
	cert := &ssh.Certificate{Key: edSSH, CertType: ssh.UserCert, ValidBefore: ssh.CertTimeInfinity,
		ValidPrincipals: []string{"user"},
		Permissions:     ssh.Permissions{Extensions: map[string]string{"permit-pty": ""}}}
	if err := cert.SignCert(rand.Reader, caSigner); err != nil {
		t.Fatal(err)
	}
	certLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(cert)))

	cases := map[string]string{
		"empty":           "   ",
		"options":         `no-pty ` + good,
		"from option":     `from="10.0.0.1" ` + good,
		"two lines":       good + "\n" + good,
		"carriage return": good[:20] + "\r" + good[20:],
		"not a key":       "ssh-ed25519 not-base64",
		"certificate":     certLine,
		"rsa 2048":        strings.TrimSpace(string(ssh.MarshalAuthorizedKey(rsa2048Pub))),
		"dsa":             "ssh-dss AAAAB3NzaC1kc3MAAACBAOX2",
		"sk key":          "sk-ssh-ed25519@openssh.com AAAAGnNrLXNzaC1lZDI1NTE5QG9wZW5zc2guY29tAAAAIHXX",
	}
	for name, in := range cases {
		if _, _, err := parsePublicKey(in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	for name, in := range map[string]string{
		"ed25519 with comment": good,
		"ecdsa":                strings.TrimSpace(string(ssh.MarshalAuthorizedKey(ecPub))),
		"rsa 3072":             strings.TrimSpace(string(ssh.MarshalAuthorizedKey(rsa3072Pub))),
	} {
		typ, b64, err := parsePublicKey(in)
		if err != nil {
			t.Errorf("%s: refused: %v", name, err)
			continue
		}
		if typ == "" || b64 == "" || strings.Contains(typ+b64, " ") {
			t.Errorf("%s: bad fields %q %q", name, typ, b64)
		}
	}
	// Only type and base64 come back: the client's comment never does.
	_, b64, _ := parsePublicKey(good + " secret-comment-xyz")
	if strings.Contains(b64, "secret") {
		t.Fatal("comment leaked into base64")
	}
}

func authorizedKeysPath(f *fixture) string {
	return filepath.Join(f.srv.Home, ".ssh", "authorized_keys")
}

func TestGrantAccessWritesRestrictedLine(t *testing.T) {
	ctx := context.Background()
	f, v := mcpFixture(t)
	client := ed25519Line(t, "client-comment-xyz")
	before := f.authorizedKeys(t)

	g, err := f.svc.GrantAccess(ctx, v.ID, Actor{ID: "laptop", Name: "laptop"}, client, time.Hour)
	if err != nil {
		t.Fatalf("GrantAccess: %v", err)
	}
	ak := f.authorizedKeys(t)
	if !strings.HasPrefix(ak, before) {
		t.Fatalf("existing bytes changed:\n%s", ak)
	}
	fields := strings.Fields(client)
	// The PC counts the hour from its own clock, a moment after GoProxy did.
	_, tail, _ := strings.Cut(ak, "goproxy-mcp:"+g.ID+":")
	secs, _, _ := strings.Cut(tail, ":")
	wantExp, _ := strconv.ParseInt(secs, 10, 64)
	if late := wantExp - g.Expires.Unix(); late < 0 || late > 30 {
		t.Fatalf("the access ends %d s after the time GoProxy names\n%s", late, ak)
	}
	wantTag := "goproxy-mcp:" + g.ID + ":" + itoa(wantExp) + ":laptop"
	wantLine := `restrict,pty,expiry-time="` + time.Unix(wantExp, 0).Local().Format("20060102150405") + `",command="$HOME/.ssh/goproxy-mcp-` + g.ID + `.sh" ` + fields[0] + " " + fields[1] + " " + wantTag
	if !strings.Contains(ak, wantLine+"\n") {
		t.Fatalf("line missing.\nwant %s\nfile:\n%s", wantLine, ak)
	}
	if strings.Contains(ak, "client-comment-xyz") {
		t.Fatal("client's comment was written")
	}
	if !strings.HasPrefix(g.KnownHosts, "[127.0.0.1]:") {
		t.Fatalf("known_hosts = %q", g.KnownHosts)
	}
	own, _ := f.svc.PublicKey()
	ownB64 := strings.Fields(own)[1]
	if strings.Contains(g.KnownHosts, ownB64) || strings.Contains(g.KnownHosts, own) {
		t.Fatal("GoProxy's own key leaked into the result")
	}
	if g.User != "alice" || g.Port == 0 || g.Host != "127.0.0.1" {
		t.Fatalf("grant = %+v", g)
	}
	if f.svc.ActiveGrants("laptop") != 1 {
		t.Fatal("grant not tracked")
	}
	info, err := os.Stat(authorizedKeysPath(f))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("authorized_keys mode: %v %v", info, err)
	}
}

func TestGrantAccessKeepsFinalNewlineRule(t *testing.T) {
	ctx := context.Background()
	f, v := mcpFixture(t)
	other := ed25519Line(t, "other")
	// No final newline: the grant adds one before appending.
	if err := os.WriteFile(authorizedKeysPath(f), []byte(f.authorizedKeys(t)+other), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.GrantAccess(ctx, v.ID, Actor{ID: "laptop", Name: "laptop"}, ed25519Line(t, "c"), time.Hour); err != nil {
		t.Fatal(err)
	}
	ak := f.authorizedKeys(t)
	if !strings.Contains(ak, other+"\n") {
		t.Fatalf("final line without newline was joined:\n%q", ak)
	}
}

func TestGrantAccessDropsExpiredKeepsLive(t *testing.T) {
	ctx := context.Background()
	f, v := mcpFixture(t)
	live := ed25519Line(t, "x")
	expired := ed25519Line(t, "y")
	far := time.Now().Add(24 * time.Hour).Unix()
	body := f.authorizedKeys(t) +
		expired + " goproxy-mcp:deadbeef:1\n" +
		live + " goproxy-mcp:cafe:" + itoa(far) + "\n"
	if err := os.WriteFile(authorizedKeysPath(f), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.GrantAccess(ctx, v.ID, Actor{ID: "laptop", Name: "laptop"}, ed25519Line(t, "c"), time.Hour); err != nil {
		t.Fatal(err)
	}
	ak := f.authorizedKeys(t)
	if strings.Contains(ak, "deadbeef") {
		t.Fatal("expired line kept")
	}
	if !strings.Contains(ak, "goproxy-mcp:cafe:") {
		t.Fatal("live line removed")
	}
}

// grantOverPassword runs the grant script on a PC reached with the password,
// so the test can change the files GoProxy's own key lives in.
func grantOverPassword(t *testing.T, f *fixture, v View, line string) (sshxResult, error) {
	t.Helper()
	host, port := f.addr(t)
	c, err := sshx.Dial(context.Background(), sshx.Target{IP: net.ParseIP(host), Port: port, User: v.User, HostKey: v.HostKey},
		ssh.Password(testPassword))
	if err != nil {
		t.Fatalf("password login: %v", err)
	}
	defer func() { _ = c.Close() }()
	typ, b64, err := parsePublicKey(line)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Run(context.Background(), grantScriptFor(typ, b64, "abcd1234", time.Now().Add(time.Hour).Unix()))
	return sshxResult{exit: res.Exit}, err
}

type sshxResult struct{ exit int }

func TestGrantScriptCreatesSSHDir(t *testing.T) {
	f, v := mcpFixture(t)
	if err := os.RemoveAll(filepath.Join(f.srv.Home, ".ssh")); err != nil {
		t.Fatal(err)
	}
	res, err := grantOverPassword(t, f, v, ed25519Line(t, "c"))
	if err != nil || res.exit != 0 {
		t.Fatalf("exit %d err %v", res.exit, err)
	}
	dir, err := os.Stat(filepath.Join(f.srv.Home, ".ssh"))
	if err != nil || dir.Mode().Perm() != 0o700 {
		t.Fatalf("~/.ssh: %v %v", dir, err)
	}
	if !strings.Contains(f.authorizedKeys(t), "goproxy-mcp:abcd1234:") {
		t.Fatal("line not written into a new file")
	}
}

func TestGrantScriptRefusesReadOnlyAuthorizedKeys(t *testing.T) {
	f, v := mcpFixture(t)
	ak := authorizedKeysPath(f)
	if err := os.Chmod(ak, 0o400); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(ak, 0o600) }()
	before, _ := os.ReadFile(ak)
	res, _ := grantOverPassword(t, f, v, ed25519Line(t, "c"))
	if res.exit == 0 {
		t.Skip("running as a user who can write a read-only file")
	}
	after, _ := os.ReadFile(ak)
	if string(before) != string(after) {
		t.Fatal("file changed although it was not writable")
	}
}

func TestGrantAccessFailsWithoutDate(t *testing.T) {
	ctx := context.Background()
	f, v := mcpFixture(t)
	failing := "#!/bin/sh\nexit 1\n"
	if err := os.WriteFile(filepath.Join(f.srv.Bin, "date"), []byte(failing), 0o755); err != nil {
		t.Fatal(err)
	}
	before := f.authorizedKeys(t)
	if _, err := f.svc.GrantAccess(ctx, v.ID, Actor{ID: "laptop", Name: "laptop"}, ed25519Line(t, "c"), time.Hour); err == nil {
		t.Fatal("grant succeeded without a working date")
	}
	if f.authorizedKeys(t) != before {
		t.Fatal("authorized_keys changed although the grant failed")
	}
}

func TestGrantAccessRefusesBadDurationAndKey(t *testing.T) {
	ctx := context.Background()
	f, v := mcpFixture(t)
	if _, err := f.svc.GrantAccess(ctx, v.ID, Actor{ID: "k", Name: "k"}, ed25519Line(t, "c"), 0); err == nil {
		t.Fatal("zero duration accepted")
	}
	if _, err := f.svc.GrantAccess(ctx, v.ID, Actor{ID: "k", Name: "k"}, ed25519Line(t, "c"), MaxAccessDuration+time.Minute); err == nil {
		t.Fatal("over 8 hours accepted")
	}
	if _, err := f.svc.GrantAccess(ctx, v.ID, Actor{ID: "k", Name: "k"}, `no-pty `+ed25519Line(t, "c"), time.Hour); err == nil {
		t.Fatal("options accepted")
	}
}

func TestRevokeAccessRemovesLines(t *testing.T) {
	ctx := context.Background()
	f, v := mcpFixture(t)
	g, err := f.svc.GrantAccess(ctx, v.ID, Actor{ID: "laptop", Name: "laptop"}, ed25519Line(t, "c"), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	tag := "goproxy-mcp:" + g.ID + ":"
	if !strings.Contains(f.authorizedKeys(t), tag) {
		t.Fatal("grant line missing")
	}
	f.svc.RevokeAccess("laptop", v.ID)
	deadline := time.Now().Add(10 * time.Second)
	for strings.Contains(f.authorizedKeys(t), tag) {
		if time.Now().After(deadline) {
			t.Fatal("revoke did not remove the line")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if f.svc.ActiveGrants("laptop") != 0 {
		t.Fatal("grant still tracked after revoke")
	}
	if !strings.Contains(f.authorizedKeys(t), "ssh-") {
		t.Fatal("GoProxy's own key was removed too")
	}
}

func TestRevokeAccessOnlyTheKeyAsked(t *testing.T) {
	ctx := context.Background()
	f, v := mcpFixture(t)
	if _, err := f.svc.GrantAccess(ctx, v.ID, Actor{ID: "a", Name: "a"}, ed25519Line(t, "1"), time.Hour); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.GrantAccess(ctx, v.ID, Actor{ID: "b", Name: "b"}, ed25519Line(t, "2"), time.Hour); err != nil {
		t.Fatal(err)
	}
	f.svc.RevokeAccess("a", v.ID)
	deadline := time.Now().Add(10 * time.Second)
	for f.svc.ActiveGrants("a") != 0 {
		if time.Now().After(deadline) {
			t.Fatal("revoke did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if f.svc.ActiveGrants("b") != 1 {
		t.Fatal("another key's grant was taken")
	}
}

func TestKnownHostsLine(t *testing.T) {
	hk := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIH comment"
	if got := knownHostsLine("pc.lan", 22, hk); got != "pc.lan ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIH" {
		t.Fatalf("port 22: %q", got)
	}
	if got := knownHostsLine("pc.lan", 2222, hk); got != "[pc.lan]:2222 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIH" {
		t.Fatalf("port 2222: %q", got)
	}
	if knownHostsLine("pc.lan", 22, "") != "" {
		t.Fatal("empty host key should give no line")
	}
}

func TestFirstRunes(t *testing.T) {
	if got := firstRunes("héllo wörld", 5); got != "héllo" {
		t.Fatalf("firstRunes = %q", got)
	}
	if got := firstRunes("ab", 5); got != "ab" {
		t.Fatalf("short string = %q", got)
	}
}

func TestCommandScriptQuotesSingleQuotes(t *testing.T) {
	got := commandScript("echo 'a'")
	want := "sh -c 'echo '\\''a'\\''' </dev/null"
	if !strings.Contains(got, want) {
		t.Fatalf("commandScript = %q, want %q", got, want)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// A grant survives a GoProxy restart through the owner tag in its
// authorized_keys comment, so revoking the key still removes it; the session
// wrapper script is installed and removed with the line.
func TestGrantPersistsOwnerAndWrapperAcrossRestart(t *testing.T) {
	ctx := context.Background()
	f, v := mcpFixture(t)
	g, err := f.svc.GrantAccess(ctx, v.ID, Actor{ID: "laptop", Name: "laptop"}, ed25519Line(t, "x"), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(f.srv.Home, ".ssh", "goproxy-mcp-"+g.ID+".sh")
	raw, err := os.ReadFile(wrapper)
	if err != nil {
		t.Fatalf("wrapper script: %v", err)
	}
	if !strings.Contains(string(raw), "owner laptop") || !strings.Contains(string(raw), "SSH_ORIGINAL_COMMAND") {
		t.Fatalf("wrapper script content:\n%s", raw)
	}
	if info, _ := os.Stat(wrapper); info == nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("wrapper mode = %v", info)
	}
	// Simulate a restart: the in-memory grant list is gone, the PC keeps the line.
	f.svc.grants.mu.Lock()
	f.svc.grants.byID = map[string]mcpGrant{}
	f.svc.grants.mu.Unlock()
	f.svc.RevokeAccess("laptop")
	waitNoTemporaryLines(t, f)
	for range 100 {
		if _, err := os.Stat(wrapper); os.IsNotExist(err) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("wrapper script remained after revoke")
}
