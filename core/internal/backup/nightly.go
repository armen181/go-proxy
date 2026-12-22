package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/atomicfile"
	"github.com/goproxy/goproxy-core/internal/config"
)

const (
	// FileExt is the ending of a backup file.
	FileExt = ".gpbackup"
	// nameTime is the date in a file name, in local time.
	nameTime      = "2006-01-02-150405"
	nightlyPrefix = "goproxy-nightly-"
	nightlyHour   = 3
	defaultFolder = "backups"
)

var (
	// nightlyName are the only files that are ever deleted.
	nightlyName = regexp.MustCompile(`^goproxy-nightly-(\d{4}-\d\d-\d\d-\d{6})\.gpbackup$`)
	nightlyTemp = regexp.MustCompile(`^\.goproxy-nightly-\d+\.tmp$`)
)

// FileName is the name of a backup that the owner makes. The nightly backup
// never deletes a file of this name.
func FileName(at time.Time) string { return "goproxy-backup-" + at.Format(nameTime) + FileExt }

// Nightly makes one backup a night, or as soon as GoProxy runs again after a
// night it was off.
type Nightly struct {
	svc   *Service
	alert func(why string)
	now   func() time.Time
	wake  chan struct{}

	mu     sync.Mutex
	last   time.Time // of the newest backup in folder
	folder string
	failed string    // why the last try did not work ("" = it did)
	tried  time.Time // when that was
}

// NightlyStatus is how the nightly backup is doing.
type NightlyStatus struct {
	Last          time.Time // zero: none yet
	Error         string    // why the last try failed
	PassphraseSet bool
}

// NewNightly returns the nightly backup of svc. alert is told once about a
// failure, and again only after a backup has worked.
func NewNightly(svc *Service, alert func(why string)) *Nightly {
	return &Nightly{svc: svc, alert: alert, now: time.Now, wake: make(chan struct{}, 1)}
}

// Run looks every minute whether a backup is due. It does not make one at
// once: right after the start nobody listens for an alert yet.
func (n *Nightly) Run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	n.look()
	for {
		select {
		case <-ctx.Done():
			return
		case <-n.wake:
		case <-t.C:
		}
		n.tick()
	}
}

// Changed is called when the settings or the passphrase are new: a failed
// backup is tried again now.
func (n *Nightly) Changed() {
	n.mu.Lock()
	n.tried = time.Time{}
	n.mu.Unlock()
	select {
	case n.wake <- struct{}{}:
	default:
	}
}

// Status is how it went.
func (n *Nightly) Status() NightlyStatus {
	n.mu.Lock()
	defer n.mu.Unlock()
	return NightlyStatus{Last: n.last, Error: n.failed, PassphraseSet: exists(n.passphrasePath())}
}

// Folder is where the backups go with these settings.
func (n *Nightly) Folder(s config.NightlyBackup) string {
	if s.Folder != "" {
		return s.Folder
	}
	return filepath.Join(n.svc.DataDir, defaultFolder)
}

// look finds the newest backup and reports whether one is due now.
func (n *Nightly) look() (s config.NightlyBackup, now time.Time, due bool) {
	s, now = n.svc.Config().Settings.Nightly(), n.now()
	n.mu.Lock()
	defer n.mu.Unlock()
	if !s.Enabled {
		n.failed, n.tried = "", time.Time{}
		return s, now, false
	}
	if folder := n.Folder(s); folder != n.folder {
		n.folder, n.last = folder, time.Time{}
	}
	// A disk that is taken away during the day is no reason for a backup: the
	// date of the last one is kept.
	if files, err := nightlyFiles(n.folder, now); err == nil {
		n.last = time.Time{}
		if len(files) > 0 {
			n.last = files[len(files)-1].at
		}
	}
	if !n.last.Before(lastNight(now)) {
		n.failed = ""
		return s, now, false
	}
	// Without a battery the clock starts in 1970 until the network sets it.
	return s, now, now.Sub(n.tried) >= time.Hour && now.Year() >= 2000
}

func (n *Nightly) tick() {
	s, now, due := n.look()
	if !due {
		return
	}
	err := n.make(n.Folder(s), s.Folder == "", s.Keep, now)
	if errors.Is(err, ErrBusy) {
		return // the next minute
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err == nil {
		n.last, n.failed, n.tried = now, "", time.Time{}
		return
	}
	news := n.failed == ""
	n.failed, n.tried = err.Error(), now
	if news && n.alert != nil {
		n.alert(n.failed)
	}
}

// lastNight is the last moment a backup was due.
func lastNight(now time.Time) time.Time {
	at := time.Date(now.Year(), now.Month(), now.Day(), nightlyHour, 0, 0, 0, now.Location())
	if at.After(now) {
		at = at.AddDate(0, 0, -1)
	}
	return at
}

// make writes one backup and then deletes the oldest ones above keep.
func (n *Nightly) make(folder string, own bool, keep int, now time.Time) error {
	phrase, err := n.passphrase()
	if err != nil {
		return err
	}
	if own {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			return err
		}
	} else if fi, err := os.Stat(folder); err != nil || !fi.IsDir() {
		// Not made here: with the disk not connected the backups would fill
		// the place where it belongs.
		return fmt.Errorf("the folder %s does not exist (is its disk connected?)", folder)
	}
	n.removeTemps(folder)
	f, err := os.CreateTemp(folder, "."+nightlyPrefix+"*.tmp") // mode 0600
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }() // gone already when all went well
	err = n.svc.Write(f, phrase)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(folder, nightlyPrefix+now.Format(nameTime)+FileExt)); err != nil {
		return err
	}
	if err := syncDir(folder); err != nil {
		return err
	}
	files, err := nightlyFiles(folder, now)
	if err != nil {
		return err
	}
	for _, old := range files[:max(0, len(files)-keep)] {
		if err := os.Remove(filepath.Join(folder, old.name)); err != nil {
			return fmt.Errorf("an old backup cannot be deleted: %w", err)
		}
	}
	return nil
}

type nightlyFile struct {
	name string
	at   time.Time
}

// nightlyFiles are the nightly backups in a folder, the oldest first. A date
// in the future is from a wrong clock: such a file does not count.
func nightlyFiles(folder string, now time.Time) ([]nightlyFile, error) {
	list, err := os.ReadDir(folder)
	if err != nil {
		return nil, err
	}
	var files []nightlyFile
	for _, e := range list {
		m := nightlyName.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		at, err := time.ParseInLocation(nameTime, m[1], now.Location())
		if err == nil && !at.After(now) {
			files = append(files, nightlyFile{e.Name(), at})
		}
	}
	slices.SortFunc(files, func(a, b nightlyFile) int { return a.at.Compare(b.at) })
	return files, nil
}

// removeTemps clears what a power cut in the middle of a backup left.
func (n *Nightly) removeTemps(folder string) {
	list, _ := os.ReadDir(folder)
	for _, e := range list {
		if nightlyTemp.MatchString(e.Name()) && e.Type().IsRegular() {
			_ = os.Remove(filepath.Join(folder, e.Name()))
		}
	}
}

func (n *Nightly) passphrasePath() string { return filepath.Join(n.svc.DataDir, PassphraseFile) }

// SavePassphrase keeps the passphrase of the nightly backups in its own file.
func (n *Nightly) SavePassphrase(p string) error {
	if err := CheckPassphrase(p); err != nil {
		return err
	}
	return atomicfile.WriteFile(n.passphrasePath(), []byte(p+"\n"), 0o600)
}

func (n *Nightly) passphrase() (string, error) {
	path := n.passphrasePath()
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", errors.New("no passphrase is saved; set it in Settings, Backup")
	}
	if err != nil {
		return "", err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", errors.New("other users of this computer can read the saved passphrase; set a new one in Settings, Backup")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	p := strings.TrimSuffix(string(raw), "\n")
	if err := CheckPassphrase(p); err != nil {
		return "", fmt.Errorf("the saved passphrase cannot be used: %w", err)
	}
	return p, nil
}
