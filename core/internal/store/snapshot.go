package store

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
)

// SnapshotFile is one file as it was when the snapshot was taken: Size bytes
// from R. What is written to it later is not in it.
type SnapshotFile struct {
	Name string
	Size int64
	R    io.ReadCloser
}

// Snapshot returns what the Statistics page and the account states are built
// from, for a backup. What waits for its next write is written first. Recorded
// request bodies are not part of it.
func (s *Store) Snapshot() ([]SnapshotFile, error) {
	s.Flush()
	var files []SnapshotFile
	add := func(name string, open func() (io.ReadCloser, int64, error)) error {
		r, size, err := open()
		if os.IsNotExist(err) {
			return nil // nothing was saved in it yet
		}
		if err != nil {
			for _, f := range files {
				_ = f.R.Close()
			}
			return err
		}
		files = append(files, SnapshotFile{Name: name, Size: size, R: r})
		return nil
	}
	if err := add(requestsFileName, s.Log.snapshot); err != nil {
		return nil, err
	}
	if err := add(hoursFileName, s.Hours.snapshot); err != nil {
		return nil, err
	}
	// These two are replaced as a whole at each write: an open file stays as it is.
	for _, name := range []string{ledgerFileName, stateFileName} {
		if err := add(name, func() (io.ReadCloser, int64, error) { return OpenSized(filepath.Join(s.dataDir, name)) }); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// OpenSized opens a file for reading up to its present end.
func OpenSized(path string) (io.ReadCloser, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return struct {
		io.Reader
		io.Closer
	}{io.LimitReader(f, fi.Size()), f}, fi.Size(), nil
}

// snapshot is the content of the log now. The lock keeps an append from being
// caught half written.
func (l *RequestLog) snapshot() (io.ReadCloser, int64, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.mem {
		b := bytes.Clone(l.buf) // appends and trims work in place
		return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
	}
	return OpenSized(l.path)
}

func (h *HourLog) snapshot() (io.ReadCloser, int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return OpenSized(h.path)
}

// TotalRequests is the number of requests the statistics know.
func (s *Store) TotalRequests() int64 {
	s.Hours.mu.Lock()
	defer s.Hours.mu.Unlock()
	var n int64
	for _, v := range s.Hours.rows {
		n += v.Requests
	}
	return n
}
