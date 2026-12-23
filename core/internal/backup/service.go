package backup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sessions"
	"github.com/goproxy/goproxy-core/internal/store"
)

const (
	// MinPassphrase is the shortest passphrase, in characters.
	MinPassphrase = 10
	maxPassphrase = 1024 // bytes
	// MaxUpload is the largest backup file that is taken.
	MaxUpload = 512 << 20
)

// ErrBusy: one backup or restore at a time (each key derivation takes 64 MB).
var ErrBusy = errors.New("another backup or restore is running; try again in a moment")

// CheckPassphrase says what is wrong with a new passphrase.
func CheckPassphrase(p string) error {
	switch {
	case utf8.RuneCountInString(p) < MinPassphrase:
		return fmt.Errorf("the passphrase must have at least %d characters", MinPassphrase)
	case len(p) > maxPassphrase:
		return errors.New("the passphrase is too long")
	case strings.ContainsFunc(p, unicode.IsControl):
		return errors.New("the passphrase must be one line of text")
	}
	return nil
}

// Service makes and restores the backups of one GoProxy.
type Service struct {
	DataDir, ConfigPath string
	Config              func() *config.Config
	// ConfigPassword encrypts config.json here ("" = plain text).
	ConfigPassword func() string
	Store          *store.Store
	Sessions       *sessions.Registry
	// SaveState writes the account states as they are now.
	SaveState func()

	mu sync.Mutex
}

// Write writes a backup of everything to w. Nothing is written to w when the
// files cannot be read.
func (s *Service) Write(w io.Writer, passphrase string) error {
	if !s.mu.TryLock() {
		return ErrBusy
	}
	defer s.mu.Unlock()
	m, items, err := s.collect()
	defer func() {
		for _, it := range items {
			_ = it.r.Close()
		}
	}()
	if err != nil {
		return err
	}
	return writeArchive(w, passphrase, m, items)
}

// collect opens the files of a backup as they are now. The config is the live
// one: a backup must open without the password of config.json.
func (s *Service) collect() (Manifest, []item, error) {
	var items []item
	cfg := s.Config()
	cfg.WrittenBy = config.BuildVersion
	raw, err := json.Marshal(cfg)
	if err != nil {
		return Manifest{}, nil, err
	}
	add := func(name string, size int64, r io.ReadCloser) { items = append(items, item{File{name, size}, r}) }
	add(configFile, int64(len(raw)), io.NopCloser(bytes.NewReader(raw)))

	s.SaveState()
	files, err := s.Store.Snapshot()
	if err != nil {
		return Manifest{}, items, err
	}
	for _, f := range files {
		add(f.Name, f.Size, f.R)
	}
	list, err := s.Sessions.Snapshot()
	if err != nil {
		return Manifest{}, items, err
	}
	add("sessions.json", int64(len(list)), io.NopCloser(bytes.NewReader(list)))
	for _, k := range kinds {
		if slices.ContainsFunc(items, func(it item) bool { return it.Name == k.name }) {
			continue
		}
		r, size, err := store.OpenSized(filepath.Join(s.DataDir, k.name))
		if errors.Is(err, os.ErrNotExist) && !k.must {
			continue
		}
		if err != nil {
			return Manifest{}, items, err
		}
		add(k.name, size, r)
	}
	return Manifest{
		Created: time.Now().UTC().Truncate(time.Second), Version: config.BuildVersion, Computer: computerOf(cfg),
		Accounts: len(cfg.Accounts), Users: len(cfg.Users), PCs: len(cfg.Machines), Requests: s.Store.TotalRequests(),
	}, items, nil
}

// computerOf is the host name in the comment of GoProxy's SSH key.
func computerOf(c *config.Config) string {
	if c.SSHIdentity == nil {
		return ""
	}
	_, host, _ := strings.Cut(strings.TrimSpace(c.SSHIdentity.PublicKey), " goproxy@")
	return host
}

// Preview is what a backup holds and what the owner should know before
// restoring it.
type Preview struct {
	Manifest
	Notes []string `json:"notes"`
}

// Check reads a backup to its end and changes nothing.
func (s *Service) Check(r io.Reader, passphrase string) (Preview, error) {
	if !s.mu.TryLock() {
		return Preview{}, ErrBusy
	}
	defer s.mu.Unlock()
	p := Preview{Notes: []string{}}
	var err error
	p.Manifest, err = readArchive(r, passphrase, func(name string, r io.Reader) error {
		if name != configFile {
			_, err := io.Copy(io.Discard, r)
			return err
		}
		_, theirs, err := s.adopt(r)
		if err != nil {
			return err
		}
		mine := addresses(s.Config().Settings)
		if theirs := addresses(theirs); theirs != mine {
			p.Notes = append(p.Notes, "This GoProxy keeps its own addresses: "+mine+". In the backup they are: "+theirs+
				". Devices that use the old ones need the new address, or change it in Settings afterwards.")
		}
		return nil
	})
	if err != nil {
		return Preview{}, err
	}
	if config.VersionNewer(p.Version, config.BuildVersion) {
		p.Notes = append(p.Notes, "It was made by a newer GoProxy ("+p.Version+", this is "+config.BuildVersion+"). Update this one first, or settings it does not know are lost.")
	}
	return p, nil
}

func addresses(s config.Settings) string {
	at := func(ip string, port int) string { return net.JoinHostPort(ip, strconv.Itoa(port)) }
	return "proxy " + at(s.ProxyBind, s.ProxyPort) + ", web UI " + at(s.AdminBind, s.AdminPort)
}

// adopt reads the config of a backup and fits it to this computer: the owner
// must find the web UI where it is now, and another GoProxy may still use the
// old ports. It also returns the settings as they are in the backup.
func (s *Service) adopt(r io.Reader) (*config.Config, config.Settings, error) {
	raw, err := io.ReadAll(r)
	if err != nil {
		return nil, config.Settings{}, err
	}
	c := new(config.Config)
	if json.Unmarshal(raw, c) != nil {
		return nil, config.Settings{}, errDamaged
	}
	theirs, mine := c.Normalize().Settings, s.Config().Settings
	c.Settings.ProxyBind, c.Settings.ProxyPort = mine.ProxyBind, mine.ProxyPort
	c.Settings.AdminBind, c.Settings.AdminPort = mine.AdminBind, mine.AdminPort
	c.Settings.DSHGatewayPort = mine.DSHGatewayPort
	return c, theirs, nil
}
