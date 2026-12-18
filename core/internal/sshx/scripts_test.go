//go:build !windows

package sshx

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/sshx/sshtest"
	"golang.org/x/crypto/ssh"
)

func dialTest(t *testing.T) (*Client, *sshtest.Server) {
	t.Helper()
	ctx := context.Background()
	s := sshtest.Start(t, sshtest.Options{Password: "pw"})
	ip, port := serverAddr(t, s)
	_, line, err := ProbeHostKey(ctx, ip, port)
	if err != nil {
		t.Fatal(err)
	}
	c, err := Dial(ctx, Target{IP: ip, Port: port, User: "alice", HostKey: line}, ssh.Password("pw"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, s
}

func TestWriteFileScriptRoundTrip(t *testing.T) {
	ctx := context.Background()
	c, s := dialTest(t)

	data := []byte("line with 'single' and \"double\" quotes\n" +
		"$HOME ${PATH} $(id) `date` \\backslash \\n\n" +
		"EOF\n" +
		"GP_EOF_0123456789abcdef\n" +
		"no trailing newline, \x00 nul and unicode é")
	script, err := WriteFileScript("opencode/test.json", data, "600")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run(ctx, script); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(s.Home, ".config", "opencode", "test.json")
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("content = %q, want %q", got, data)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}

	// A second write replaces the file and keeps the trailing newline state.
	withNL := []byte("second\n")
	script, err = WriteFileScript("opencode/test.json", withNL, "0644")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Run(ctx, script); err != nil {
		t.Fatal(err)
	}
	got, _ = os.ReadFile(target)
	fi, _ = os.Stat(target)
	if !bytes.Equal(got, withNL) || fi.Mode().Perm() != 0o644 {
		t.Errorf("second write = %q mode %v", got, fi.Mode().Perm())
	}
	entries, _ := os.ReadDir(filepath.Dir(target))
	if len(entries) != 1 {
		t.Errorf("temp files left behind: %d entries", len(entries))
	}
}

func TestWriteFileScriptRejectsBadPath(t *testing.T) {
	for _, rel := range []string{"", "../x", "a/../../x", "/etc/passwd", "a b", "a$b", "a`b`", "a;b", "dir/"} {
		if _, err := WriteFileScript(rel, []byte("x"), "600"); err == nil {
			t.Errorf("WriteFileScript(%q) accepted", rel)
		}
	}
	for _, mode := range []string{"", "rw", "60", "77777", "6;0"} {
		if _, err := WriteFileScript("ok.json", []byte("x"), mode); err == nil {
			t.Errorf("mode %q accepted", mode)
		}
	}
	if _, err := WriteFileScript("opencode/service.json", []byte("{}"), "600"); err != nil {
		t.Errorf("valid path rejected: %v", err)
	}
}

func TestReadConfigFilesScript(t *testing.T) {
	ctx := context.Background()
	c, s := dialTest(t)
	dir := filepath.Join(s.Home, ".config", "opencode")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte("{\n  \"provider\": {\"goproxy\": {\"models\": {\"a\": {}}}},\n  \"x\": \"é\"\n}\n")
	if err := os.WriteFile(filepath.Join(dir, "opencode.json"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	// Long enough to be wrapped by base64 on macOS.
	long := bytes.Repeat([]byte("abcdefghij"), 30)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), long, 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := c.Run(ctx, ReadConfigFilesScript("opencode.json", "opencode.jsonc", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	files := ParseConfigFiles(res.Stdout)
	if len(files) != 2 {
		t.Fatalf("files = %d, want 2 (jsonc missing): %q", len(files), res.Stdout)
	}
	if !bytes.Equal(files["opencode.json"], body) {
		t.Errorf("opencode.json = %q", files["opencode.json"])
	}
	if !bytes.Equal(files["config.json"], long) {
		t.Errorf("config.json differs")
	}
	if _, ok := files["opencode.jsonc"]; ok {
		t.Error("missing file reported")
	}
}

func TestReadConfigFilesScriptRejectsBadNames(t *testing.T) {
	ctx := context.Background()
	c, _ := dialTest(t)
	res, _ := c.Run(ctx, ReadConfigFilesScript("../secrets", "ok.json"))
	if res.Exit == 0 {
		t.Error("bad name did not fail the script")
	}
	if len(ParseConfigFiles(res.Stdout)) != 0 {
		t.Error("bad name script printed files")
	}
}

func TestParseConfigFilesSkipsGarbage(t *testing.T) {
	out := []byte("noise\n@@FILE a.json e30=\n@@FILE bad !!!\n@@FILE\n")
	got := ParseConfigFiles(out)
	want := map[string][]byte{"a.json": []byte("{}")}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ParseConfigFiles = %v, want %v", got, want)
	}
}

func TestRunStreamLines(t *testing.T) {
	ctx := context.Background()
	c, _ := dialTest(t)

	type rec struct {
		stderr bool
		line   string
	}
	var got []rec
	script := "echo one\necho two >&2\nprintf 'three\\r\\n'\nprintf partial\n"
	res, err := c.RunStream(ctx, script, func(stderr bool, line string) {
		got = append(got, rec{stderr, line})
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(res.Stdout) != "one\nthree\r\npartial" || string(res.Stderr) != "two\n" {
		t.Errorf("result stdout %q stderr %q", res.Stdout, res.Stderr)
	}
	var stdoutLines, stderrLines []string
	for _, r := range got {
		if r.stderr {
			stderrLines = append(stderrLines, r.line)
		} else {
			stdoutLines = append(stdoutLines, r.line)
		}
	}
	if !reflect.DeepEqual(stdoutLines, []string{"one", "three", "partial"}) {
		t.Errorf("stdout lines = %q", stdoutLines)
	}
	if !reflect.DeepEqual(stderrLines, []string{"two"}) {
		t.Errorf("stderr lines = %q", stderrLines)
	}
}

func TestRunStreamExitCode(t *testing.T) {
	ctx := context.Background()
	c, _ := dialTest(t)
	var lines []string
	res, err := c.RunStream(ctx, "echo a\nexit 4\n", func(_ bool, line string) {
		lines = append(lines, line)
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Exit != 4 || strings.Join(lines, "|") != "a" {
		t.Errorf("exit %d lines %q", res.Exit, lines)
	}
}

func TestRemoveFileScript(t *testing.T) {
	ctx := context.Background()
	c, s := dialTest(t)
	target := filepath.Join(s.Home, ".config", "opencode", "goproxy-mcp.key")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	script, err := RemoveFileScript("opencode/goproxy-mcp.key")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // a file that is already gone is fine
		res, err := c.Run(ctx, script)
		if err != nil || res.Exit != 0 {
			t.Fatalf("run: %v exit %d", err, res.Exit)
		}
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Errorf("file still there: %v", err)
	}
	for _, rel := range []string{"", "../x", "/etc/passwd", "a;b", "dir/"} {
		if _, err := RemoveFileScript(rel); err == nil {
			t.Errorf("RemoveFileScript(%q) accepted", rel)
		}
	}
}
