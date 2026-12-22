//go:build !windows

package machines

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// noTemporaryFiles fails when WriteFile left one of its files anywhere.
func (f *fixture) noTemporaryFiles(t *testing.T) {
	t.Helper()
	if left, _ := exec.Command("find", f.srv.Home, "-name", ".goproxy-*").Output(); len(left) > 0 {
		t.Errorf("temporary files left: %s", left)
	}
}

// A path and a content arrive exactly as sent, whatever a shell would make of
// them, and nothing in them runs.
func TestWriteAndReadBackOddFiles(t *testing.T) {
	onEveryPC(t, func(t *testing.T, f *fixture, v View) {
		ctx := context.Background()
		content := "it's $(touch pwned) `touch pwned` \"q\" \\n\nGOPROXY_EOF\n}\ngp_main\n@@ERR perm\nя€😀\r\n\tno newline at the end"
		for _, name := range []string{"plain.txt", "a b.txt", "it's.txt", "-rf", "--help", "$(touch pwned)", "`touch pwned`", "new\nline", "';touch pwned;'",
			"\"", "\\", "*", "#x", "~", "я€", "sub/-x/$HOME"} {
			for _, path := range []string{name, "~/" + name, filepath.Join(f.srv.Home, name)} {
				if path == "~" {
					continue // the home folder itself
				}
				size, err := f.svc.WriteFile(ctx, v.ID, testActor, path, []byte(content+path), false, true)
				if err != nil || size != int64(len(content+path)) {
					t.Fatalf("write %q: %d, %v", path, size, err)
				}
				raw, err := os.ReadFile(filepath.Join(f.srv.Home, name))
				if err != nil || string(raw) != content+path {
					t.Fatalf("%q on disk: %q, %v", path, raw, err)
				}
				part, err := f.svc.ReadFile(ctx, v.ID, testActor, path, 0, MaxFileRead)
				if err != nil || part.Text != content+path || part.Next != size || part.Size != size || part.Start != 0 || part.NotUTF8 {
					t.Fatalf("read %q: %+v, %v", path, part, err)
				}
			}
		}
		if found, _ := exec.Command("find", f.srv.Home, "-name", "pwned").Output(); len(found) > 0 {
			t.Errorf("a path or a content ran as a command: %s", found)
		}
		f.noTemporaryFiles(t)
	})
}

// Replacing and appending keep the file's mode and a symlink; a new file gets
// the user's normal mode. An empty content is one.
func TestWriteKeepsTheModeAndTheLink(t *testing.T) {
	onEveryPC(t, func(t *testing.T, f *fixture, v View) {
		ctx := context.Background()
		real, link := filepath.Join(f.srv.Home, "real.sh"), filepath.Join(f.srv.Home, "link.sh")
		if err := os.WriteFile(real, []byte("one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real.sh", link); err != nil {
			t.Fatal(err)
		}
		for i, c := range []struct {
			mode os.FileMode
			add  bool
			data string
			want string
		}{{0o751, false, "two\n", "two\n"}, {0o604, true, "three", "two\nthree"}, {0o640, true, "", "two\nthree"}, {0o600, false, "", ""}} {
			if err := os.Chmod(real, c.mode); err != nil {
				t.Fatal(err)
			}
			if _, err := f.svc.WriteFile(ctx, v.ID, testActor, "link.sh", []byte(c.data), c.add, false); err != nil {
				t.Fatalf("%d: %v", i, err)
			}
			raw, _ := os.ReadFile(real)
			fi, err := os.Stat(real)
			if err != nil || string(raw) != c.want || fi.Mode().Perm() != c.mode {
				t.Errorf("%d: %q with mode %v, want %q with %v", i, raw, fi.Mode().Perm(), c.want, c.mode)
			}
			if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Errorf("%d: the link was replaced (%v)", i, err)
			}
		}
		for _, add := range []bool{false, true} {
			name := fmt.Sprint("new-", add)
			if _, err := f.svc.WriteFile(ctx, v.ID, testActor, name, []byte("x"), add, false); err != nil {
				t.Fatal(err)
			}
			if fi, err := os.Stat(filepath.Join(f.srv.Home, name)); err != nil || fi.Mode().Perm() != 0o666&^umask(t) {
				t.Errorf("a new file has mode %v, %v", fi.Mode().Perm(), err)
			}
		}
		f.noTemporaryFiles(t)
	})
}

// Every refusal says why, and changes nothing.
func TestFileRefusals(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may open everything")
	}
	onEveryPC(t, func(t *testing.T, f *fixture, v View) {
		ctx := context.Background()
		home := f.srv.Home
		write := func(name, text string, mode os.FileMode) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(home, name), []byte(text), mode); err != nil {
				t.Fatal(err)
			}
		}
		for _, dir := range []string{"folder", "closed", "readonly"} {
			if err := os.Mkdir(filepath.Join(home, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		write("closed/file", "x", 0o644)
		write("readonly/file", "old", 0o644)
		write("secret", "old", 0o000)
		write("fixed", "old", 0o444)
		write("binary", "ELF\x00\x01", 0o644)
		if err := syscall.Mkfifo(filepath.Join(home, "pipe"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("folder", filepath.Join(home, "to-folder")); err != nil {
			t.Fatal(err)
		}
		for dir, mode := range map[string]os.FileMode{"closed": 0, "readonly": 0o555} {
			if err := os.Chmod(filepath.Join(home, dir), mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(home, dir), 0o755) })
		}

		for path, want := range map[string]string{"nothing": "does not exist", "folder": "a folder", "folder/": "a folder", "to-folder": "a folder",
			"nowhere/file": "does not exist", "closed/file": "no permission", "secret": "no permission", "binary": "binary file",
			"pipe": "not a regular file", "/dev/zero": "not a regular file", "": "path is empty", "a\x00b": "NUL byte"} {
			if part, err := f.svc.ReadFile(ctx, v.ID, testActor, path, 0, 100); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("read %q: %+v, %v, want %q", path, part, err, want)
			}
		}
		for path, want := range map[string]string{"folder": "a folder", "folder/": "a folder", "to-folder": "a folder", "nowhere/file": "create_folders",
			"closed/file": "no permission", "closed/new": "no permission", "readonly/file": "no permission", "fixed": "no permission",
			"pipe": "not a regular file", "/dev/null": "not a regular file", "": "path is empty", "a\x00b": "NUL byte"} {
			for _, add := range []bool{false, true} {
				if _, err := f.svc.WriteFile(ctx, v.ID, testActor, path, []byte("new"), add, false); err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("write %q (append %v): %v, want %q", path, add, err, want)
				}
			}
		}
		if _, err := f.svc.WriteFile(ctx, v.ID, testActor, "readonly/new/file", []byte("x"), false, true); err == nil || !strings.Contains(err.Error(), "could not make the folder") {
			t.Errorf("make a folder without permission: %v", err)
		}
		for _, name := range []string{"readonly/file", "fixed"} {
			if raw, err := os.ReadFile(filepath.Join(home, name)); err != nil || string(raw) != "old" {
				t.Errorf("%s: %q, %v", name, raw, err)
			}
		}
		if _, err := f.svc.WriteFile(ctx, v.ID, testActor, "big", make([]byte, MaxFileWrite+1), false, false); err == nil || !strings.Contains(err.Error(), "append") {
			t.Errorf("too much content: %v", err)
		}
		f.noTemporaryFiles(t)
	})
}

// When the disk is full the old file stays as it was.
func TestAFailedWriteChangesNothing(t *testing.T) {
	for _, tool := range []string{"base64", "mv", "chmod"} {
		f, v := mcpFixture(t)
		path := filepath.Join(f.srv.Home, "file")
		if err := os.WriteFile(path, []byte("old"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.srv.Bin, tool), []byte("#!/bin/sh\n[ \"$1\" = -d ] && printf half\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, add := range []bool{false, true} {
			if _, err := f.svc.WriteFile(context.Background(), v.ID, testActor, "file", []byte("new"), add, false); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
				t.Errorf("%s fails: %v", tool, err)
			}
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "old" {
			t.Errorf("%s fails: the file is %q, %v", tool, raw, err)
		}
		f.noTemporaryFiles(t)
	}
}

// The largest content fits, and a large file is appended to in one step.
func TestWriteLimits(t *testing.T) {
	f, v := mcpFixture(t)
	ctx := context.Background()
	data := []byte(strings.Repeat("я", MaxFileWrite/2))
	for i := range 2 {
		if size, err := f.svc.WriteFile(ctx, v.ID, testActor, "big", data, true, false); err != nil || size != int64((i+1)*MaxFileWrite) {
			t.Fatalf("append %d: %d, %v", i, size, err)
		}
	}
	if err := os.Truncate(filepath.Join(f.srv.Home, "big"), maxAppendTo+1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.WriteFile(ctx, v.ID, testActor, "big", data, true, false); err == nil || !strings.Contains(err.Error(), "larger than 64 MB") {
		t.Errorf("append to a huge file: %v", err)
	}
	if size, err := f.svc.WriteFile(ctx, v.ID, testActor, "big", []byte("small"), false, false); err != nil || size != 5 {
		t.Errorf("replace a huge file: %d, %v", size, err)
	}
}

// Reading in parts gives the whole text; bytes that are no UTF-8 are reported
// and never stop the reader.
func TestReadFileInParts(t *testing.T) {
	onEveryPC(t, func(t *testing.T, f *fixture, v View) {
		ctx := context.Background()
		text := strings.Repeat("я€😀x", 300)
		if err := os.WriteFile(filepath.Join(f.srv.Home, "text"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, limit := range []int{7, 1000, MaxFileRead} {
			var got strings.Builder
			var off int64
			for {
				part, err := f.svc.ReadFile(ctx, v.ID, testActor, "text", off, limit)
				if err != nil || part.Start != off || part.Size != int64(len(text)) || part.NotUTF8 {
					t.Fatalf("limit %d at %d: %+v, %v", limit, off, part, err)
				}
				got.WriteString(part.Text)
				if off = part.Next; part.Next == part.Size || got.Len() > 200 && limit == 7 {
					break
				}
			}
			if !strings.HasPrefix(text, got.String()) || limit != 7 && got.String() != text {
				t.Errorf("limit %d: %d bytes differ", limit, got.Len())
			}
		}
		latin := "caf\xe9 \xe9\xe9\xe9\xe9\xe9\xe9 fin"
		if err := os.WriteFile(filepath.Join(f.srv.Home, "latin"), []byte(latin), 0o600); err != nil {
			t.Fatal(err)
		}
		part, err := f.svc.ReadFile(ctx, v.ID, testActor, "latin", 0, 100)
		if err != nil || !part.NotUTF8 || !strings.HasPrefix(part.Text, "caf� ") || part.Next != int64(len(latin)) {
			t.Errorf("not UTF-8: %+v, %v", part, err)
		}
		for off, steps := int64(0), 0; off < int64(len(latin)); steps++ {
			if part, err = f.svc.ReadFile(ctx, v.ID, testActor, "latin", off, 1); err != nil || part.Next <= off || steps > len(latin) {
				t.Fatalf("no progress at %d: %+v, %v", off, part, err)
			}
			off = part.Next
		}
		if part, err := f.svc.ReadFile(ctx, v.ID, testActor, "text", 1<<40, 10); err != nil || part.Text != "" || part.Next != int64(len(text)) {
			t.Errorf("behind the end: %+v, %v", part, err)
		}
	})
}

// The activity list has the path, without secrets, and never the content.
func TestFileActivityHasNoContent(t *testing.T) {
	f, v := mcpFixture(t)
	ctx := context.Background()
	const secret = "sk-test-0123456789abcdefghijklmnop"
	if _, err := f.svc.WriteFile(ctx, v.ID, testActor, "notes-"+secret, []byte("CONTENT-MARK"), false, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ReadFile(ctx, v.ID, testActor, "notes-"+secret, 0, 100); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, a := range f.svc.Activity(v.ID) {
		if line := fmt.Sprint(a); strings.Contains(line, "CONTENT-MARK") || strings.Contains(line, secret) {
			t.Errorf("activity %s", line)
		}
		if a.Action == "File written by tester" || a.Action == "File read by tester" {
			if seen++; a.Detail != "notes-[REDACTED]" || a.Result != "ok" {
				t.Errorf("%+v", a)
			}
		}
	}
	if seen != 2 {
		t.Errorf("%d entries, want 2", seen)
	}
}
