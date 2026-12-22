// Package backup makes one encrypted file with everything needed to move
// GoProxy to another computer or to bring it back, and restores it.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

const (
	manifestFile = "manifest.json"
	configFile   = "config.json"
	// PassphraseFile holds the passphrase of the nightly backup.
	PassphraseFile = "backup-passphrase"
)

// kind is a file a backup can hold. Any other name in an archive is refused,
// so a name is never used as a path.
type kind struct {
	name string
	max  int64
	must bool
	// stays: a restore without this file leaves the present one where it is.
	stays bool
}

// kinds are the files of a backup (runbook 4a8 says why the others are not).
var kinds = []kind{
	{name: configFile, max: 32 << 20, must: true},
	{name: config.AdminCredentialsFile, max: 64 << 10, must: true},
	{name: "state.json", max: 32 << 20},
	{name: "sessions.json", max: 64 << 20},
	{name: "requests.log", max: 64 << 20},
	{name: "usage-ledger.json", max: 256 << 20},
	{name: "usage-hours.jsonl", max: 512 << 20},
	{name: "audit.log", max: 16 << 20},
	{name: "mcp-history.log", max: 16 << 20},
	{name: PassphraseFile, max: 4 << 10},
	// goproxy.sh names this file in the start command.
	{name: "open-design-control-key", max: 4 << 10, stays: true},
}

func kindOf(name string) (kind, bool) {
	for _, k := range kinds {
		if k.name == name {
			return k, true
		}
	}
	return kind{}, false
}

// File is an entry of the list in a backup.
type File struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// Manifest is the first entry of a backup: what is in it.
type Manifest struct {
	Created time.Time `json:"created"`
	Version string    `json:"version"` // of GoProxy
	// Computer is the host name in GoProxy's SSH key ("" without Remote PCs).
	Computer string `json:"computer,omitempty"`
	Accounts int    `json:"accounts"`
	Users    int    `json:"users"`
	PCs      int    `json:"pcs"`
	Requests int64  `json:"requests"`
	Files    []File `json:"files"`
}

// item is a file to put into a backup: size bytes from r.
type item struct {
	File
	r io.ReadCloser
}

// writeArchive writes the sealed archive of the items to w.
func writeArchive(w io.Writer, passphrase string, m Manifest, items []item) error {
	m.Files = nil
	for _, it := range items {
		if k, ok := kindOf(it.Name); !ok || it.Size > k.max {
			return fmt.Errorf("%s (%d MB) does not fit in a backup", it.Name, it.Size>>20)
		}
		m.Files = append(m.Files, it.File)
	}
	list, err := json.Marshal(m)
	if err != nil {
		return err
	}
	sealed, err := newSealer(w, passphrase)
	if err != nil {
		return err
	}
	zipped := gzip.NewWriter(sealed)
	out := tar.NewWriter(zipped)
	put := func(name string, size int64, write func() error) error {
		if err := out.WriteHeader(&tar.Header{Name: name, Size: size, Mode: 0o600, ModTime: m.Created, Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		return write()
	}
	if err := put(manifestFile, int64(len(list)), func() error { _, err := out.Write(list); return err }); err != nil {
		return err
	}
	for _, it := range items {
		if err := put(it.Name, it.Size, func() error { _, err := io.Copy(out, it.r); return err }); err != nil {
			return fmt.Errorf("%s: %w", it.Name, err)
		}
	}
	for _, c := range []io.Closer{out, zipped, sealed} {
		if err := c.Close(); err != nil {
			return err
		}
	}
	return nil
}

// readArchive opens a backup and gives each file to take. What take gets is
// authentic, but only when readArchive returns nil is the backup complete.
func readArchive(r io.Reader, passphrase string, take func(name string, r io.Reader) error) (Manifest, error) {
	var m Manifest
	sealed, err := newOpener(r, passphrase)
	if err != nil {
		return m, err
	}
	zipped, err := gzip.NewReader(sealed)
	if err != nil {
		return m, sealed.explain(err)
	}
	in := tar.NewReader(zipped)
	h, err := in.Next()
	if err != nil {
		return m, sealed.explain(err)
	}
	if h.Name != manifestFile || h.Size > 1<<20 || json.NewDecoder(in).Decode(&m) != nil {
		return m, sealed.explain(errDamaged)
	}
	missing := map[string]int64{}
	for _, f := range m.Files {
		k, ok := kindOf(f.Name)
		if !ok {
			return m, foreign(f.Name)
		}
		if f.Size < 0 || f.Size > k.max {
			return m, errTooBig
		}
		if _, twice := missing[f.Name]; twice {
			return m, errDamaged
		}
		missing[f.Name] = f.Size
	}
	for _, k := range kinds {
		if _, ok := missing[k.name]; k.must && !ok {
			return m, errDamaged
		}
	}
	for {
		h, err := in.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return m, sealed.explain(err)
		}
		size, ok := missing[h.Name]
		if !ok || h.Typeflag != tar.TypeReg {
			return m, foreign(h.Name)
		}
		if h.Size != size {
			return m, errDamaged
		}
		delete(missing, h.Name)
		if err := take(h.Name, explained{in, sealed}); err != nil {
			return m, err
		}
	}
	// Only the last chunk proves that nothing is cut off.
	if n, err := io.ReadFull(zipped, make([]byte, 1)); n > 0 || err != io.EOF {
		return m, sealed.explain(err)
	}
	if len(missing) > 0 {
		return m, errDamaged
	}
	return m, nil
}

func foreign(name string) error {
	return &FileError{fmt.Sprintf("The backup holds %q, which does not belong in a backup.", name)}
}

// explained reads a file of the archive. Its errors are those of the backup
// file, so that take can tell them from a full disk.
type explained struct {
	r io.Reader
	o *opener
}

func (e explained) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF {
		err = e.o.explain(err)
	}
	return n, err
}
