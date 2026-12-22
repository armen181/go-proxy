//go:build !windows

package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openHistory(t *testing.T, path string, low bool) *History {
	t.Helper()
	h, err := OpenHistory(path, func() bool { return low }, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func list(t *testing.T, h *History, pc, key string, limit int) HistoryPage {
	t.Helper()
	page, err := h.List(pc, key, limit)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func lines(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(raw), "\n")
}

// Each call is one line with who, where, what and how it ended. Refused calls
// are in it; output, contents and secrets are not.
func TestEveryCallIsInTheHistory(t *testing.T) {
	e := newEnv(t)
	const secret = "sk-test-0123456789abcdefghijklmnop"
	const mark = "CONTENT-MARK"
	e.ok("run_command", map[string]any{"command": "echo OUT-MARK; exit 3 # " + secret})
	e.call("run_command", map[string]any{"pc": "Other PC", "command": "id"})
	e.call("run_command", map[string]any{"pc": e.pc, "command": "sleep 5", "timeout_seconds": 1})
	e.ok("write_file", map[string]any{"path": "notes", "content": mark})
	e.ok("read_file", map[string]any{"path": "notes"})
	e.call("read_file", map[string]any{"pc": e.pc, "path": "nothing"})
	job := data(e.ok("start_job", map[string]any{"command": "echo OUT-MARK", "name": "n"}))["job"].(string)
	e.waitState(job, "done")
	e.ok("job_output", map[string]any{"job": job})
	e.call("list_pcs", map[string]any{})
	e.call("get_ssh_access", map[string]any{"pc": e.pc, "public_key": "ssh-ed25519 " + mark, "minutes": 5})
	e.call("run_command", map[string]any{"pc": e.pc, "command": strings.Repeat("long ", 500)})
	e.post(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"no_such_tool ` + secret + `"}}`)

	page := list(t, e.hist, "", "", HistoryListMax)
	var got []string
	for i, c := range page.Entries {
		if c.KeyID != e.keyID || c.Key != "laptop" || time.Since(c.Time) > time.Minute || c.MS < 0 {
			t.Errorf("%+v", c)
		}
		if i > 0 && c.Time.After(page.Entries[i-1].Time) {
			t.Error("not the newest first")
		}
		if c.Tool != "job_status" {
			got = append(got, fmt.Sprintf("%s|%s|%.40s|%.60s|%v", c.Tool, c.PC, c.Detail, c.Result, c.Failed))
		}
	}
	want := []string{
		"no_such_tool [REDACTED]|||unknown tool|true",
		"run_command|Office PC|" + strings.Repeat("long ", 8) + "|exit 127|false",
		"get_ssh_access|Office PC|5 minutes|",
		"list_pcs|||ok|false",
		"job_output|Office PC|" + job + "|done, exit 0, 9 bytes read|false",
		"start_job|Office PC|echo OUT-MARK|started " + job + "|false",
		"read_file|Office PC|nothing|",
		"read_file|Office PC|notes|12 of 12 bytes read|false",
		"write_file|Office PC|notes|12 bytes written|false",
		"run_command|Office PC|sleep 5|the command did not finish within 1 seconds",
		"run_command|Other PC|id|",
		"run_command|Office PC|echo OUT-MARK; exit 3 # [REDACTED]|exit 3|false",
	}
	if len(got) != len(want) {
		t.Fatalf("%d lines, want %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
	for i := range want {
		if !strings.HasPrefix(got[i], want[i]) || strings.HasSuffix(want[i], "|") && !strings.HasSuffix(got[i], "|true") {
			t.Errorf("line %d: %s\nwant %s", i, got[i], want[i])
		}
	}
	for _, c := range page.Entries {
		if c.PC == "Other PC" && c.PCID != "" {
			t.Errorf("a PC the key may not use has its id in the history: %+v", c)
		}
		if len([]rune(c.Detail)) > 400 {
			t.Errorf("%d characters of detail", len([]rune(c.Detail)))
		}
	}
	raw, err := os.ReadFile(e.histPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{secret, mark, e.token} {
		if strings.Contains(string(raw), s) {
			t.Errorf("the file has %q", s)
		}
	}
	for _, s := range []string{secret, mark, "OUT-MARK", "notes", "sleep 5", e.token} {
		if strings.Contains(e.logged(), s) {
			t.Errorf("the log has %q:\n%s", s, e.logged())
		}
	}
	if n := strings.Count(string(raw), "OUT-MARK"); n != 2 { // the two commands
		t.Errorf("OUT-MARK %d times in the file: an output got into it", n)
	}
}

// A request without a valid key, or while the server is off, is no call of a key.
func TestHistoryHasOnlyCallsOfKeys(t *testing.T) {
	e := newEnv(t)
	const body = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_pcs"}}`
	e.postWith(t.Context(), "Bearer gpm_wrong", body)
	e.enabled.Store(false)
	e.post(body)
	if n := len(list(t, e.hist, "", "", 10).Entries); n != 0 {
		t.Errorf("%d entries", n)
	}
}

// The history is there after a restart, in a file only the owner can read.
func TestHistorySurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), HistoryFile)
	h := openHistory(t, path, false)
	now := time.Now().UTC().Truncate(time.Second)
	for i := range 5 {
		h.add(Call{Time: now.Add(time.Duration(i) * time.Second), KeyID: fmt.Sprint("k", i%2), Key: fmt.Sprint("key ", i),
			PCID: fmt.Sprint("p", i%3), PC: fmt.Sprint("pc ", i), Tool: "run_command", Detail: fmt.Sprint(i), Result: "exit 0"})
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v, %v", fi, err)
	}
	h = openHistory(t, path, false)
	for _, c := range []struct {
		pc, key string
		limit   int
		want    string
	}{{"", "", 10, "43210"}, {"", "", 2, "43"}, {"p0", "", 10, "30"}, {"", "k1", 10, "31"}, {"p0", "k1", 10, "3"}, {"p0", "k1", 0, ""}, {"p9", "", 10, ""}} {
		page := list(t, h, c.pc, c.key, c.limit)
		got := ""
		for _, e := range page.Entries {
			got += e.Detail
		}
		if got != c.want {
			t.Errorf("%+v: %q", c, got)
		}
		// Whatever the filter: all there is to choose from, by the newest name.
		if want := []NameOf{{"k0", "key 4"}, {"k1", "key 3"}}; fmt.Sprint(page.Keys) != fmt.Sprint(want) {
			t.Errorf("keys %v", page.Keys)
		}
		if want := []NameOf{{"p1", "pc 4"}, {"p0", "pc 3"}, {"p2", "pc 2"}}; fmt.Sprint(page.PCs) != fmt.Sprint(want) {
			t.Errorf("PCs %v", page.PCs)
		}
	}
}

// Calls older than 90 days are neither shown nor kept, and a damaged line does
// not hide the others.
func TestHistoryAge(t *testing.T) {
	path := filepath.Join(t.TempDir(), HistoryFile)
	line := func(age time.Duration, detail string) string {
		b, _ := json.Marshal(Call{Time: time.Now().Add(-age), KeyID: "k", Tool: "t", Detail: detail, Result: "ok"})
		return string(b) + "\n"
	}
	if err := os.WriteFile(path, []byte(line(91*24*time.Hour, "old")+"{damaged\n"+line(89*24*time.Hour, "young")), 0o600); err != nil {
		t.Fatal(err)
	}
	h := openHistory(t, path, false)
	if page := list(t, h, "", "", 10); len(page.Entries) != 1 || page.Entries[0].Detail != "young" {
		t.Errorf("%+v", page.Entries)
	}
	if raw, _ := os.ReadFile(path); strings.Contains(string(raw), `"old"`) {
		t.Error("the old call is still in the file")
	}
	// The file is cleaned now and then; the list is right in between, too.
	h.add(Call{Time: time.Now().Add(-91 * 24 * time.Hour), KeyID: "gone", Tool: "t", Detail: "old", Result: "ok"})
	if page := list(t, h, "", "", 10); len(page.Entries) != 1 || len(page.Keys) != 1 {
		t.Errorf("%+v", page)
	}
}

// Low-write mode: the calls are listed at once and written later, together.
func TestHistoryInLowWriteMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), HistoryFile)
	low := true
	h, err := OpenHistory(path, func() bool { return low }, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	add := func(n int) {
		for range n {
			h.add(Call{Time: time.Now(), KeyID: "k", Tool: "t", Result: "ok"})
		}
	}
	add(3)
	if n, m := lines(t, path), len(list(t, h, "", "", 10).Entries); n != 0 || m != 3 {
		t.Errorf("%d lines written, %d listed; want 0 and 3", n, m)
	}
	h.mu.Lock()
	h.timer.Stop()
	h.timer, h.every = nil, 50*time.Millisecond
	h.mu.Unlock()
	add(1)
	for end := time.Now().Add(5 * time.Second); lines(t, path) != 4; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d lines after the time", lines(t, path))
		}
	}
	h.mu.Lock()
	h.every = time.Hour
	h.mu.Unlock()
	add(1)
	if n, m := lines(t, path), len(list(t, h, "", "", 10).Entries); n != 4 || m != 5 {
		t.Errorf("%d lines written, %d listed; want 4 and 5", n, m)
	}
	low = false // the mode was switched off: the next call writes all
	add(1)
	if n := lines(t, path); n != 6 {
		t.Errorf("%d lines after the mode was switched off, want 6", n)
	}
	low = true
	add(historyWaiting)
	if n := lines(t, path); n != 6+historyWaiting {
		t.Errorf("%d lines, want no more than %d waiting", n, historyWaiting)
	}
	add(2)
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if n := lines(t, path); n != 8+historyWaiting {
		t.Errorf("%d lines after the stop", n)
	}
}

// No history is no reason to fail.
func TestNoHistory(t *testing.T) {
	var h *History
	h.add(Call{})
	if page, err := h.List("", "", 10); err != nil || page.Entries == nil || page.PCs == nil || page.Keys == nil {
		t.Errorf("%+v, %v", page, err)
	}
	if err := h.Close(); err != nil {
		t.Error(err)
	}
}
