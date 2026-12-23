package backup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/goproxy/goproxy-core/internal/atomicfile"
	"github.com/goproxy/goproxy-core/internal/config"
)

// A restore has two halves. Stage unpacks the backup into pendingDir while
// GoProxy runs. ApplyPending puts the files in place at the next start, before
// anything reads them. Renaming pendingDir to applyingDir is the point of no
// return: before it nothing has changed, after it every start goes on until
// all files are in place. So GoProxy never runs with a mix of old and new.
const (
	stagingPrefix = "restore-new-"
	pendingDir    = "restore-pending"
	applyingDir   = "restore-applying"
	planFile      = "restore.json"
	// beforePrefix and the time name the folder with the replaced files.
	beforePrefix = "before-restore-"
)

// replaced are the files a restore takes away besides those of the backup:
// copies GoProxy would fall back to, and passwords of the replaced login.
var replaced = []string{configFile + ".bak", "state.json.bak", "sessions.json.bak", config.AdminCredentialsBackup, config.AdminInitialPasswordFile}

// plan is planFile: what is staged and where the old files go.
type plan struct {
	Manifest
	Before string            `json:"before"`
	Sums   map[string]string `json:"sums"` // SHA-256 of each staged file
}

// Restored is a restore that this start has finished.
type Restored struct {
	Manifest
	Before string // the folder with the replaced files, in the data folder
}

// NotDoneError is a restore that was given up. Nothing has changed.
type NotDoneError struct{ Err error }

func (e *NotDoneError) Error() string {
	return "the backup was not restored; nothing has changed: " + e.Err.Error()
}
func (e *NotDoneError) Unwrap() error { return e.Err }

// Stage checks a backup and unpacks it for the next start.
func (s *Service) Stage(r io.Reader, passphrase string) (Manifest, error) {
	if !s.mu.TryLock() {
		return Manifest{}, ErrBusy
	}
	defer s.mu.Unlock()
	dir, err := os.MkdirTemp(s.DataDir, stagingPrefix)
	if err != nil {
		return Manifest{}, err
	}
	defer func() { _ = os.RemoveAll(dir) }() // gone already when all went well
	p := plan{Before: beforePrefix + time.Now().Format("20060102-150405"), Sums: map[string]string{}}
	p.Manifest, err = readArchive(r, passphrase, func(name string, r io.Reader) error {
		if name == configFile {
			c, _, err := s.adopt(r)
			if err != nil {
				return err
			}
			raw, err := config.Marshal(c, s.ConfigPassword())
			if err != nil {
				return err
			}
			r = bytes.NewReader(raw)
		}
		sum, err := writeFile(filepath.Join(dir, name), r)
		p.Sums[name] = sum
		return err
	})
	if err != nil {
		return Manifest{}, err
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return Manifest{}, err
	}
	if err := atomicfile.WriteFile(filepath.Join(dir, planFile), raw, 0o600); err != nil {
		return Manifest{}, err
	}
	pending := filepath.Join(s.DataDir, pendingDir)
	if err := os.RemoveAll(pending); err != nil { // an earlier one, never applied
		return Manifest{}, err
	}
	if err := os.Rename(dir, pending); err != nil {
		return Manifest{}, err
	}
	return p.Manifest, syncDir(s.DataDir)
}

// writeFile writes a new private file to the disk and returns its SHA-256.
func writeFile(path string, r io.Reader) (string, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), r)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return hex.EncodeToString(h.Sum(nil)), err
}

// beforeStep is called before each change of a restore. Tests stop there.
var beforeStep = func() error { return nil }

// ApplyPending finishes a staged restore. It must run before anything in the
// data folder is read. nil, nil: there was none. A *NotDoneError: GoProxy can
// start as it was. Any other error: the change of files has begun but could
// not be finished, and GoProxy must not start before it is.
func ApplyPending(dataDir, configPath, configPassword string) (*Restored, error) {
	left, _ := filepath.Glob(filepath.Join(dataDir, stagingPrefix+"*"))
	for _, dir := range left {
		_ = os.RemoveAll(dir) // of a crash while unpacking
	}
	pending, applying := filepath.Join(dataDir, pendingDir), filepath.Join(dataDir, applyingDir)
	if _, err := os.Stat(applying); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(pending); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err := checkStaged(pending, configPassword); err != nil {
			_ = os.RemoveAll(pending)
			return nil, &NotDoneError{err}
		}
		if err := errors.Join(beforeStep(), os.Rename(pending, applying), syncDir(dataDir)); err != nil {
			return nil, err
		}
	}
	p, err := finish(applying, dataDir, configPath)
	if err != nil {
		return nil, fmt.Errorf("the restore is not finished: %w. The replaced files are in %s*. Solve this and start GoProxy again: it goes on from here", err, filepath.Join(dataDir, beforePrefix))
	}
	return &Restored{Manifest: p.Manifest, Before: p.Before}, nil
}

func readPlan(dir string) (plan, error) {
	var p plan
	raw, err := os.ReadFile(filepath.Join(dir, planFile))
	if err != nil {
		return p, err
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, err
	}
	if !strings.HasPrefix(p.Before, beforePrefix) || filepath.Base(p.Before) != p.Before {
		return p, fmt.Errorf("%s names no folder for the replaced files", planFile)
	}
	return p, nil
}

// checkStaged reports whether the unpacked files are whole and the config
// opens with the password of this start.
func checkStaged(dir, configPassword string) error {
	p, err := readPlan(dir)
	if err != nil {
		return err
	}
	for _, k := range kinds {
		want, ok := p.Sums[k.name]
		if !ok {
			if k.must {
				return fmt.Errorf("%s is missing", k.name)
			}
			continue
		}
		f, err := os.Open(filepath.Join(dir, k.name))
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		_ = f.Close()
		if err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != want {
			return fmt.Errorf("%s has changed since it was unpacked", k.name)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, configFile))
	if err != nil {
		return err
	}
	return config.Unmarshal(raw, configPassword, new(config.Config))
}

// finish puts each staged file in place and the one it replaces into the
// folder. Every step is a rename and can be repeated, so it goes on where an
// earlier start was cut off.
func finish(applying, dataDir, configPath string) (plan, error) {
	p, err := readPlan(applying)
	if err != nil {
		return p, err
	}
	before := filepath.Join(dataDir, p.Before)
	if err := os.MkdirAll(before, 0o700); err != nil {
		return p, err
	}
	swap := func(name string, isNew bool) error {
		staged, dest, kept := filepath.Join(applying, name), filepath.Join(dataDir, name), filepath.Join(before, name)
		if base, ok := strings.CutPrefix(name, configFile); ok {
			dest = configPath + base
		}
		if isNew && !exists(staged) {
			return nil // done by an earlier start
		}
		if exists(dest) && !exists(kept) {
			if err := move(dest, kept); err != nil {
				return err
			}
		}
		if isNew {
			return move(staged, dest)
		}
		return nil
	}
	for _, k := range kinds {
		_, isNew := p.Sums[k.name]
		if !isNew && k.stays {
			continue
		}
		if err := swap(k.name, isNew); err != nil {
			return p, err
		}
	}
	for _, name := range replaced {
		if err := swap(name, false); err != nil {
			return p, err
		}
	}
	if err := errors.Join(syncDir(before), syncDir(filepath.Dir(configPath)), syncDir(dataDir), beforeStep()); err != nil {
		return p, err
	}
	// In one step as well: a folder without its plan would stop every start.
	done := filepath.Join(dataDir, stagingPrefix+"done")
	if err := os.Rename(applying, done); err != nil {
		return p, err
	}
	_ = os.RemoveAll(done) // else the next start does it
	return p, nil
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// move renames a file, or copies it when the config folder is on another disk.
func move(from, to string) error {
	if err := beforeStep(); err != nil {
		return err
	}
	err := os.Rename(from, to)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	raw, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	if err := atomicfile.WriteFile(to, raw, 0o600); err != nil {
		return err
	}
	return os.Remove(from)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
