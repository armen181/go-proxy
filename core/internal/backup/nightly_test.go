package backup

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// nights is a GoProxy with the nightly backup on and a clock of its own.
type nights struct {
	*Nightly
	*place
	at     time.Time
	alerts []string
}

func newNights(t *testing.T, n config.NightlyBackup) *nights {
	t.Helper()
	p := newPlace(t, "home", "")
	if _, err := p.live.Update(func(c *config.Config) error { c.Settings.NightlyBackup = &n; return nil }); err != nil {
		t.Fatal(err)
	}
	x := &nights{place: p, at: time.Date(2026, 12, 23, 15, 0, 0, 0, time.Local)}
	x.Nightly = NewNightly(p.Service, func(why string) { x.alerts = append(x.alerts, why) })
	x.now = func() time.Time { return x.at }
	if err := x.SavePassphrase(testPhrase); err != nil {
		t.Fatal(err)
	}
	return x
}

// after moves the clock and looks whether a backup is due.
func (x *nights) after(d time.Duration) { x.at = x.at.Add(d); x.tick() }

func (x *nights) files(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	return names
}

func TestNightlyOncePerNight(t *testing.T) {
	x := newNights(t, config.NightlyBackup{Enabled: true, Keep: 2})
	dir := filepath.Join(x.DataDir, "backups")
	x.after(0) // turned on in the afternoon: the first one at once
	first := "goproxy-nightly-2026-12-23-150000.gpbackup"
	if got := x.files(t, dir); !slices.Equal(got, []string{first}) {
		t.Fatalf("files = %v", got)
	}
	fi, err := os.Stat(filepath.Join(dir, first))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v", fi.Mode(), err)
	}
	if di, err := os.Stat(dir); err != nil || di.Mode().Perm() != 0o700 {
		t.Errorf("folder mode = %v, %v", di.Mode(), err)
	}
	if st := x.Status(); !st.Last.Equal(x.at) || st.Error != "" {
		t.Errorf("status = %+v", st)
	}
	x.after(11*time.Hour + 59*time.Minute) // 02:59
	if got := x.files(t, dir); len(got) != 1 {
		t.Errorf("before the night: %v", got)
	}
	x.after(time.Minute) // 03:00
	x.after(time.Minute)
	x.after(20 * time.Hour)
	if got := x.files(t, dir); len(got) != 2 || got[1] != "goproxy-nightly-2026-12-24-030000.gpbackup" {
		t.Errorf("after one night: %v", got)
	}
	// The computer slept for three nights: one backup, when it is back. The
	// oldest file goes.
	x.after(80 * time.Hour)
	if got := x.files(t, dir); len(got) != 2 || got[0] == first {
		t.Errorf("after the sleep: %v", got)
	}
	// A restart looks at the files.
	again := NewNightly(x.Service, nil)
	again.now = func() time.Time { return x.at.Add(time.Minute) }
	again.tick()
	if got := x.files(t, dir); len(got) != 2 || !again.Status().Last.Equal(x.at) {
		t.Errorf("after a restart: %v, last %v", got, again.Status().Last)
	}
	// The file opens with the saved passphrase.
	f, err := os.Open(filepath.Join(dir, x.files(t, dir)[1]))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if p, err := x.Check(f, testPhrase); err != nil || p.Accounts != 1 {
		t.Errorf("check = %+v, %v", p, err)
	}
}

// Only GoProxy's own nightly files are deleted.
func TestNightlyDeletesOnlyItsOwnFiles(t *testing.T) {
	dir := t.TempDir()
	x := newNights(t, config.NightlyBackup{Enabled: true, Keep: 1, Folder: dir})
	others := []string{"goproxy-backup-2026-01-01-030000.gpbackup", "goproxy-nightly-2026-01-01-030000.gpbackup.old", "a-goproxy-nightly-2026-01-01-030000.gpbackup",
		"goproxy-nightly-2026-01-01.gpbackup", "goproxy-nightly-summer.gpbackup", "photo.jpg", ".hidden"}
	own := "goproxy-nightly-2026-01-02-030000.gpbackup"
	for _, name := range append([]string{own, ".goproxy-nightly-123.tmp"}, others...) {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	folder := "goproxy-nightly-2026-01-03-030000.gpbackup"
	if err := os.Mkdir(filepath.Join(dir, folder), 0o700); err != nil {
		t.Fatal(err)
	}
	link := "goproxy-nightly-2026-01-04-030000.gpbackup"
	if err := os.Symlink("photo.jpg", filepath.Join(dir, link)); err != nil {
		t.Fatal(err)
	}
	x.after(0)
	want := append(slices.Clone(others), folder, link, "goproxy-nightly-2026-12-23-150000.gpbackup")
	slices.Sort(want)
	if got := x.files(t, dir); !slices.Equal(got, want) {
		t.Errorf("files = %v\nwant %v", got, want)
	}
}

// A failure is one alert until a backup works again, with a new try each hour.
func TestNightlyFailureIsOneAlert(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "usb")
	x := newNights(t, config.NightlyBackup{Enabled: true, Folder: dir})
	x.after(0)
	x.after(time.Minute)
	if len(x.alerts) != 1 || !strings.Contains(x.alerts[0], "does not exist") {
		t.Fatalf("alerts = %q", x.alerts)
	}
	if st := x.Status(); !strings.Contains(st.Error, dir) || !st.Last.IsZero() {
		t.Errorf("status = %+v", st)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("the folder of a disk that is not connected was made")
	}
	x.after(2 * time.Hour)
	if len(x.alerts) != 1 {
		t.Errorf("the same failure is told again: %q", x.alerts)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	x.after(30 * time.Minute)
	if got := x.files(t, dir); len(got) != 0 {
		t.Errorf("tried again after half an hour: %v", got)
	}
	x.after(30 * time.Minute)
	if got := x.files(t, dir); len(got) != 1 || x.Status().Error != "" {
		t.Errorf("files = %v, status %+v", got, x.Status())
	}
	// Another reason in another night is news again.
	if err := os.Remove(filepath.Join(x.DataDir, PassphraseFile)); err != nil {
		t.Fatal(err)
	}
	x.after(24 * time.Hour)
	if len(x.alerts) != 2 || !strings.Contains(x.alerts[1], "passphrase") {
		t.Errorf("alerts = %q", x.alerts)
	}
	if got := x.files(t, dir); len(got) != 1 {
		t.Errorf("a failed backup left something: %v", got)
	}
	// Turned off: nothing to complain about.
	if _, err := x.live.Update(func(c *config.Config) error { c.Settings.NightlyBackup.Enabled = false; return nil }); err != nil {
		t.Fatal(err)
	}
	x.after(48 * time.Hour)
	if st := x.Status(); st.Error != "" || len(x.alerts) != 2 {
		t.Errorf("turned off: %+v, %q", st, x.alerts)
	}
}

// Off, or with a clock that was not set after a power cut, nothing is written.
func TestNightlyDoesNothing(t *testing.T) {
	off := newNights(t, config.NightlyBackup{})
	off.after(100 * time.Hour)
	unset := newNights(t, config.NightlyBackup{Enabled: true})
	unset.at = time.Unix(0, 0).Add(30 * time.Hour)
	unset.after(0)
	for name, x := range map[string]*nights{"off": off, "clock": unset} {
		if _, err := os.Stat(filepath.Join(x.DataDir, "backups")); err == nil || len(x.alerts) > 0 {
			t.Errorf("%s: a backup was made (alerts %q)", name, x.alerts)
		}
	}
	// A manual backup at the same moment is no failure.
	busy := newNights(t, config.NightlyBackup{Enabled: true})
	busy.Service.mu.Lock()
	busy.after(0)
	busy.Service.mu.Unlock()
	if len(busy.alerts) > 0 {
		t.Errorf("alerts = %q", busy.alerts)
	}
	busy.after(time.Minute)
	if busy.Status().Last.IsZero() {
		t.Error("it was not made up for a minute later")
	}
}

func TestSavedPassphrase(t *testing.T) {
	x := newNights(t, config.NightlyBackup{Enabled: true})
	path := filepath.Join(x.DataDir, PassphraseFile)
	for _, phrase := range []string{testPhrase, " keeps its spaces "} {
		if err := x.SavePassphrase(phrase); err != nil {
			t.Fatal(err)
		}
		if got, err := x.passphrase(); err != nil || got != phrase {
			t.Errorf("passphrase = %q, %v", got, err)
		}
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 || !x.Status().PassphraseSet {
		t.Errorf("mode %v, %v, status %+v", fi.Mode(), err, x.Status())
	}
	if err := x.SavePassphrase("short"); err == nil {
		t.Error("a short passphrase was taken")
	}
	// A file others can read is no secret any more.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := x.passphrase(); err == nil {
		t.Error("a passphrase that others can read was used")
	}
}

// After a start the page can say at once how old the last backup is, and a
// changed setting does not wait for the next minute.
func TestNightlyRun(t *testing.T) {
	x := newNights(t, config.NightlyBackup{Enabled: true})
	x.after(0)
	again := NewNightly(x.Service, nil)
	again.now = func() time.Time { return x.at.Add(48 * time.Hour) }
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { again.Run(ctx); close(done) }()
	wait := func(what string, ok func(NightlyStatus) bool) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); !ok(again.Status()); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%s: %+v", what, again.Status())
			}
		}
	}
	wait("at the start", func(s NightlyStatus) bool { return s.Last.Equal(x.at) })
	again.Changed()
	wait("after a change", func(s NightlyStatus) bool { return s.Last.Equal(x.at.Add(48 * time.Hour)) })
	stop()
	<-done
}
