package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"
)

// The log file grows as long as the daemon runs; goproxy.sh makes room in it
// only at a start. The daemon does the same while it runs.
const (
	logMaxBytes = 10 << 20
	logKeep     = 5
)

// logFilePath is the file that f (the daemon's stderr) writes to, or "" when it
// is none: a terminal, a pipe, journald.
func logFilePath(f *os.File) string {
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	path, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil || !filepath.IsAbs(path) {
		return ""
	}
	if now, err := os.Stat(path); err != nil || !os.SameFile(fi, now) {
		return "" // moved or deleted
	}
	return path
}

// rotateLog moves the content of the log at path to path.1 when it is larger
// than limit, as goproxy.sh does. systemd holds the file open for appending, so
// it is copied and emptied, not renamed.
func rotateLog(path string, limit int64) error {
	fi, err := os.Stat(path)
	if err != nil || fi.Size() <= limit {
		return err
	}
	for i := logKeep - 1; i > 0; i-- {
		err := os.Rename(fmt.Sprintf("%s.%d", path, i), fmt.Sprintf("%s.%d", path, i+1))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	src, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := os.OpenFile(path+".1", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path + ".1") // a full disk: the half copy only makes it worse
	}
	// Emptied also when the copy failed: a log that fills the disk is worse
	// than one that is lost.
	if terr := os.Truncate(path, 0); terr != nil {
		return terr
	}
	return err
}

func watchLogSize(ctx context.Context, f *os.File) {
	path := logFilePath(f)
	if path == "" {
		return
	}
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		if err := rotateLog(path, logMaxBytes); err != nil {
			log.Printf("WARN log rotation: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
