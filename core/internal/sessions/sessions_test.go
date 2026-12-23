package sessions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/goproxy/goproxy-core/internal/peak"
)

var t0 = time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

func TestNamePrefersTitleThenFirstPrompt(t *testing.T) {
	r := New("")
	r.Observe(Request{ID: "ses_aaaaaaaaaaaa111111", Model: "deepseek-v4.1-flash", Account: "acct-a", Time: t0,
		FirstPrompt: "  Please   refactor the router\nso that failover respects groups and also add tests for every branch  "})
	v := r.Get("ses_aaaaaaaaaaaa111111")
	if v.Name != "Please refactor the router so that failover respects groups…" {
		t.Fatalf("fallback name = %q", v.Name)
	}
	r.SetTitle("ses_aaaaaaaaaaaa111111", "Router failover respects groups\nextra line")
	if v := r.Get("ses_aaaaaaaaaaaa111111"); v.Name != "Router failover respects groups" || v.Title != "Router failover respects groups" {
		t.Fatalf("titled name = %q", v.Name)
	}
	r.Observe(Request{ID: "ses_bbbbbbbbbbbb222222", Time: t0})
	if v := r.Get("ses_bbbbbbbbbbbb222222"); v.Name != "Session …222222" {
		t.Fatalf("anonymous name = %q", v.Name)
	}
}

func TestObserveAccumulatesAndKeepsFirstPrompt(t *testing.T) {
	r := New("")
	r.Observe(Request{ID: "s1", Time: t0, FirstPrompt: "first", Input: 100, Cached: 90, Output: 5})
	r.Observe(Request{ID: "s1", Time: t0.Add(time.Minute), FirstPrompt: "second", Input: 200, Cached: 10, Output: 7, Model: "m2"})
	v := r.Get("s1")
	if v.Requests != 2 || v.InputTokens != 300 || v.CachedTokens != 100 || v.OutputTokens != 12 {
		t.Fatalf("stats %+v", v)
	}
	if v.Name != "first" || v.Model != "m2" || !v.LastSeen.Equal(t0.Add(time.Minute)) || !v.FirstSeen.Equal(t0) {
		t.Fatalf("view %+v", v)
	}
}

func TestListLast25HoursWithSubagents(t *testing.T) {
	r := New("")
	r.Observe(Request{ID: "old", Time: t0.Add(-26 * time.Hour)})
	r.Observe(Request{ID: "parent", Time: t0.Add(-time.Hour)})
	r.Observe(Request{ID: "child", ParentID: "parent", Time: t0.Add(-30 * time.Minute)})
	list := r.List(t0)
	if len(list) != 2 {
		t.Fatalf("list = %+v", list)
	}
	if list[0].ID != "child" || list[0].ParentID != "parent" || list[1].ID != "parent" {
		t.Fatalf("order/parent: %+v", list)
	}
}

func TestPauseFlagInheritedBySubagents(t *testing.T) {
	r := New("")
	r.Observe(Request{ID: "parent", Time: t0})
	r.Observe(Request{ID: "child", ParentID: "parent", Time: t0})
	if r.PausePeak("child", "parent") {
		t.Fatal("not paused yet")
	}
	if !r.SetPausePeak("parent", true) {
		t.Fatal("set on known session")
	}
	if !r.PausePeak("child", "parent") || !r.PausePeak("parent", "") {
		t.Fatal("pause not applied/inherited")
	}
	if r.SetPausePeak("nope", true) {
		t.Fatal("unknown session must return false")
	}
}

func TestResumeUntil(t *testing.T) {
	r := New("")
	r.Observe(Request{ID: "s", Time: t0})
	r.SetPausePeak("s", true)
	end := t0.Add(time.Hour)
	r.ResumeUntil("s", end)
	if !r.Resumed("s", "", t0.Add(30*time.Minute)) || r.Resumed("s", "", end.Add(time.Second)) {
		t.Fatal("resume window wrong")
	}
}

func TestPersistAndReload(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sessions.json")
	r := New(p)
	r.Observe(Request{ID: "s", Time: time.Now(), FirstPrompt: "hello world"})
	r.SetTitle("s", "Greeting")
	r.SetPausePeak("s", true)
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	r2 := New(p)
	v := r2.Get("s")
	if v.Name != "Greeting" || !v.PausePeak || v.Requests != 1 {
		t.Fatalf("reloaded %+v", v)
	}
}

func TestPausedAttemptMarksWaitingWithoutCounting(t *testing.T) {
	r := New("")
	if r.Known("s") {
		t.Fatal("unknown session reported known")
	}
	r.Observe(Request{ID: "s", Time: t0})
	if !r.Known("s") {
		t.Fatal("known session reported unknown")
	}
	r.Observe(Request{ID: "s", Time: t0.Add(time.Minute), Paused: true})
	v := r.Get("s")
	if v.Requests != 1 || !v.LastPaused.Equal(t0.Add(time.Minute)) || !v.LastSeen.Equal(t0.Add(time.Minute)) {
		t.Fatalf("paused attempt: %+v", v)
	}
}

func TestCustomPauseWindowsPerSessionInheritedBySubagents(t *testing.T) {
	r := New("")
	r.Observe(Request{ID: "parent", Time: t0})
	r.Observe(Request{ID: "child", ParentID: "parent", Time: t0})
	if w := r.PauseWindows("child", "parent"); w != nil {
		t.Fatalf("no custom windows yet, got %v", w)
	}
	win := []peak.WindowSpec{{Days: []string{"tue"}, From: "08:00", To: "08:05"}}
	if !r.SetPauseWindows("parent", win) {
		t.Fatal("set on known session")
	}
	if got := r.PauseWindows("child", "parent"); len(got) != 1 || got[0].From != "08:00" {
		t.Fatalf("child must inherit parent's custom hours, got %v", got)
	}
	if v := r.Get("parent"); len(v.PauseWindows) != 1 {
		t.Fatalf("view lacks custom hours: %+v", v)
	}
	r.SetPauseWindows("parent", nil) // back to the default schedule
	if w := r.PauseWindows("parent", ""); w != nil {
		t.Fatalf("cleared, got %v", w)
	}
	if r.SetPauseWindows("nope", win) {
		t.Fatal("unknown session must return false")
	}
}

// Statistics name sessions from the registry for up to two weeks, while the
// Sessions page still lists only the last 25 hours.
func TestFlushKeepsNamesForTwoWeeks(t *testing.T) {
	r := New("")
	now := time.Now()
	r.Observe(Request{ID: "old", FirstPrompt: "fix the router", Time: now.Add(-3 * 24 * time.Hour)})
	r.Observe(Request{ID: "ancient", FirstPrompt: "old work", Time: now.Add(-15 * 24 * time.Hour)})
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if l := r.List(now); len(l) != 0 {
		t.Fatalf("listed sessions older than 25h: %+v", l)
	}
	if v := r.Get("old"); v.Name == "" {
		t.Fatalf("3-day-old session name lost: %+v", v)
	}
	if v := r.Get("ancient"); v.ID != "" {
		t.Fatalf("15-day-old session kept: %+v", v)
	}
}

func TestDefaultPauseAppliesToNewRootSessions(t *testing.T) {
	r := New("")
	on := true
	r.SetDefaultPause(func() bool { return on })
	r.Observe(Request{ID: "root", Time: t0})
	if !r.Get("root").PausePeak {
		t.Fatal("new root session should start with pause on")
	}
	r.Observe(Request{ID: "child", ParentID: "root", Time: t0})
	if r.Get("child").PausePeak {
		t.Fatal("subagent must not be flagged by the default")
	}
	if !r.PausePeak("child", "root") {
		t.Fatal("subagent should inherit the parent's pause")
	}
	on = false
	r.Observe(Request{ID: "root", Time: t0.Add(time.Minute)})
	if !r.Get("root").PausePeak {
		t.Fatal("flipping the default must not change an existing session")
	}
	r.Observe(Request{ID: "fresh", Time: t0.Add(time.Minute)})
	if r.Get("fresh").PausePeak {
		t.Fatal("default off: new root must not be paused")
	}
}

func TestFirstPromptFullKeptUpTo2000(t *testing.T) {
	r := New("")
	long := strings.Repeat("é", 5000) // 5000 runes, no spaces
	r.Observe(Request{ID: "s", Time: t0, FirstPrompt: long})
	v := r.Get("s")
	if got := utf8.RuneCountInString(v.FirstPromptFull); got != 2000 {
		t.Fatalf("FirstPromptFull runes = %d, want 2000", got)
	}
	if !strings.HasPrefix(long, v.FirstPromptFull) {
		t.Fatal("FirstPromptFull must be the prefix of the original prompt")
	}
	r.Observe(Request{ID: "s", Time: t0.Add(time.Minute), FirstPrompt: "later"})
	if got := r.Get("s").FirstPromptFull; got != v.FirstPromptFull {
		t.Fatal("later prompts must not replace the first one")
	}
	r.Observe(Request{ID: "short", Time: t0, FirstPrompt: "  hello\n  there "})
	if got := r.Get("short").FirstPromptFull; got != "hello\n  there" {
		t.Fatalf("short full prompt = %q", got)
	}
}

// SetFlushInterval changes a running flusher; 0 flushes only at stop.
func TestSetFlushIntervalOnRunningFlusher(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	r := New(path)
	stop := make(chan struct{})
	done := make(chan struct{})
	r.SetFlushInterval(time.Hour)
	go func() { r.RunFlusher(stop, time.Hour); close(done) }()

	r.Observe(Request{ID: "ses_first", Time: t0})
	r.SetFlushInterval(20 * time.Millisecond)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), "ses_first") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("running flusher ignored the new interval")
		}
		time.Sleep(10 * time.Millisecond)
	}

	r.SetFlushInterval(0)
	r.Observe(Request{ID: "ses_second", Time: t0})
	time.Sleep(150 * time.Millisecond)
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "ses_second") {
		t.Fatal("interval 0 must not flush periodically")
	}
	close(stop)
	<-done
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), "ses_second") {
		t.Fatal("final flush at stop did not happen")
	}
}

// A backup reads the sessions from memory: low-write mode writes the file only
// when GoProxy stops.
func TestSnapshotWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	r := New(path)
	r.Observe(Request{ID: "ses_1", Time: time.Now()})
	r.SetTitle("ses_1", "Fix the login page")
	b, err := r.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the snapshot wrote the file (%v)", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := New(path).Get("ses_1").Title; got != "Fix the login page" {
		t.Errorf("title after reading the snapshot = %q", got)
	}
	// What is not on the disk yet still counts as not written.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("Flush after a snapshot wrote nothing: %v", err)
	}
}

// A write that failed is made up for by the next round, even when no request
// came in between.
func TestFailedSaveIsTriedAgain(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may write anywhere")
	}
	dir := t.TempDir()
	r := New(filepath.Join(dir, "sessions.json"))
	r.Observe(Request{ID: "ses_a", Time: time.Now()})
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if r.Flush() == nil {
		t.Fatal("a write into a folder that takes no files counts as done")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := r.Flush(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "sessions.json")); !strings.Contains(string(b), "ses_a") {
		t.Errorf("file = %s", b)
	}
}
