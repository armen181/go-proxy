package upstream

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// errEmptyCatalog is returned for a refresh that decoded to zero models. Such
// a refresh never replaces a non-empty catalog.
var errEmptyCatalog = errors.New("catalog: upstream returned no models; keeping the previous catalog")

// catalogFailMax caps the back-off after repeated refresh failures.
const catalogFailMax = 15 * time.Minute

// catalogLowWrite is the process-wide low-write switch: when on, a catalog
// file is written only when no file exists yet.
var catalogLowWrite atomic.Bool

// SetCatalogLowWrite switches catalog persistence for the whole process. In
// normal mode a file is written only when its bytes differ from what is on
// disk. In low-write mode it is written only when no file exists. The file's
// modification time is when its bytes last changed; it is read at boot as the
// fetch time of the boot catalog (which is Stale until refreshed), so nothing
// here depends on it for freshness.
func SetCatalogLowWrite(on bool) { catalogLowWrite.Store(on) }

// CatalogStore caches one provider's catalog: single-flight refreshes, serve
// stale on error with a negative cache (exponential back-off), never swap in
// an empty list, and optionally persist the raw body across restarts.
type CatalogStore struct {
	mu        sync.Mutex
	provider  config.ProviderKind
	ttl       time.Duration
	path      string // "" = no persistence
	onUpdate  func(*Catalog)
	cur       *Catalog
	fails     int
	failUntil time.Time
	lastErr   error
	inflight  *catalogFlight
}

// catalogFlight is one in-progress refresh that other callers join.
type catalogFlight struct {
	done chan struct{}
	cat  *Catalog
	err  error
}

// NewCatalogStore builds a store for one provider. When persistPath names an
// existing file, it is decoded as the boot catalog (Stale until the first
// successful refresh).
func NewCatalogStore(p config.ProviderKind, ttl time.Duration, persistPath string, onUpdate func(*Catalog)) *CatalogStore {
	s := &CatalogStore{provider: p, ttl: ttl, path: persistPath, onUpdate: onUpdate}
	if persistPath == "" {
		return s
	}
	body, err := os.ReadFile(persistPath)
	if err != nil {
		return s
	}
	cat, err := DecodeCatalog(bytes.NewReader(body), p, nil)
	if err != nil || len(cat.Models) == 0 {
		return s
	}
	if fi, err := os.Stat(persistPath); err == nil {
		cat.FetchedAt = fi.ModTime()
	}
	cat.Stale = true
	s.cur = cat
	if onUpdate != nil {
		onUpdate(cat)
	}
	return s
}

// Get returns the catalog, refreshing it through fetch when it is missing,
// stale or expired. When a refresh fails and a catalog is held, the held
// catalog is returned with Stale=true and no error. During the back-off window
// no fetch is attempted.
func (s *CatalogStore) Get(ctx context.Context, fetch func(context.Context) ([]byte, error)) (*Catalog, error) {
	s.mu.Lock()
	now := time.Now()
	if s.cur != nil && !s.cur.Stale && now.Sub(s.cur.FetchedAt) < s.ttl {
		c := s.cur
		s.mu.Unlock()
		return c, nil
	}
	if now.Before(s.failUntil) {
		if s.cur != nil {
			c := s.cur
			s.mu.Unlock()
			return c, nil
		}
		err := s.lastErr
		s.mu.Unlock()
		return nil, err
	}
	s.mu.Unlock()

	cat, err := s.Refresh(ctx, fetch)
	if err != nil && cat != nil {
		return cat, nil
	}
	return cat, err
}

// Peek returns the held catalog (possibly stale) without fetching anything,
// and whether it is fresh (not stale and inside the TTL). It never waits on
// the network, so callers that must answer quickly use it and refresh in the
// background. A nil catalog means nothing is held yet.
func (s *CatalogStore) Peek() (*Catalog, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur == nil {
		return nil, false
	}
	return s.cur, !s.cur.Stale && time.Since(s.cur.FetchedAt) < s.ttl
}

// due reports whether Get would fetch now.
func (s *CatalogStore) due() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	return now.After(s.failUntil) && (s.cur == nil || s.cur.Stale || now.Sub(s.cur.FetchedAt) >= s.ttl)
}

// Refresh fetches now (joining an in-flight refresh when there is one). On
// failure it returns the held catalog, marked Stale, together with the error;
// the error is nil only when the fetch succeeded.
func (s *CatalogStore) Refresh(ctx context.Context, fetch func(context.Context) ([]byte, error)) (*Catalog, error) {
	s.mu.Lock()
	if f := s.inflight; f != nil {
		s.mu.Unlock()
		select {
		case <-f.done:
			return f.cat, f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &catalogFlight{done: make(chan struct{})}
	s.inflight = f
	s.mu.Unlock()

	cat, body, err := s.fetchAndDecode(ctx, fetch)

	s.mu.Lock()
	if err == nil {
		s.cur = cat
		s.fails = 0
		s.failUntil = time.Time{}
		s.lastErr = nil
		f.cat = cat
	} else {
		log.Printf("catalog %s: refresh failed: %v", s.provider, err)
		s.lastErr = err
		s.failUntil = time.Now().Add(catalogBackoff(s.fails))
		s.fails++
		if s.cur != nil {
			stale := *s.cur
			stale.Stale = true
			s.cur = &stale
			f.cat = s.cur
		}
	}
	f.err = err
	s.inflight = nil
	s.mu.Unlock()

	if err == nil {
		if s.path != "" {
			if werr := s.persist(body); werr != nil {
				log.Printf("catalog %s: persist failed: %v", s.provider, werr)
			}
		}
		if s.onUpdate != nil {
			s.onUpdate(cat)
		}
	}
	close(f.done)
	return f.cat, f.err
}

// persist writes the raw body unless the file already holds it (normal mode)
// or already exists (low-write mode).
func (s *CatalogStore) persist(body []byte) error {
	old, err := os.ReadFile(s.path)
	switch {
	case err == nil && catalogLowWrite.Load():
		return nil
	case err == nil && bytes.Equal(old, body):
		return nil
	}
	return writeFileAtomic(s.path, body)
}

func (s *CatalogStore) fetchAndDecode(ctx context.Context, fetch func(context.Context) ([]byte, error)) (*Catalog, []byte, error) {
	body, err := fetch(ctx)
	if err != nil {
		return nil, nil, err
	}
	cat, err := DecodeCatalog(bytes.NewReader(body), s.provider, log.Printf)
	if err != nil {
		return nil, nil, err
	}
	if len(cat.Models) == 0 {
		return nil, nil, errEmptyCatalog
	}
	cat.FetchedAt = time.Now()
	return cat, body, nil
}

// catalogBackoff is min(60s * 2^fails, 15m).
func catalogBackoff(fails int) time.Duration {
	d := time.Minute
	for i := 0; i < fails && d < catalogFailMax; i++ {
		d *= 2
	}
	if d > catalogFailMax {
		d = catalogFailMax
	}
	return d
}

// writeFileAtomic writes data to a temp file in the same directory and renames
// it over path, so a crash never leaves a torn catalog.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".catalog-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
