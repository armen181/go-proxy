package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// checkDataDirPerms tightens the data directory to 0700 and reports, without
// touching them, regular files in it that are readable by group or others.
// Files are not chmod-ed: only the human may decide about files the daemon
// did not create. A missing directory is not an error; the store creates it.
// Callers log a returned error and keep starting.
func checkDataDirPerms(dir string, logf func(string, ...any)) error {
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("data dir %s is not a directory", dir)
	}
	if info.Mode().Perm() != 0o700 {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf("chmod data dir 0700: %w", err)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if mode := fi.Mode().Perm(); mode&0o077 != 0 {
			logf("WARN data file %s has mode %04o (group/other readable); make it private in Settings, Self-check", filepath.Join(dir, e.Name()), mode)
		}
	}
	return nil
}
