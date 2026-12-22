package upstream

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/goproxy/goproxy-core/internal/pricing"
)

// openDesignPricesTTL is how long a read of the public price list is good.
const openDesignPricesTTL = 6 * time.Hour

// openDesignPricesPath is the public price list on the control plane. It needs
// no login, so no key is ever sent with it.
const openDesignPricesPath = "/api/v1/public/model-prices"

// openDesignPriceStore remembers when the price list was last read and where
// the last good answer is kept.
type openDesignPriceStore struct {
	mu   sync.Mutex // held during a refresh: callers at the same time share it
	path string
	at   time.Time
}

// load installs the kept copy, so a restart without network has the last
// known prices.
func (s *openDesignPriceStore) load(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.path = path
	body, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if _, err := pricing.SetOpenDesignPrices(body); err != nil {
		log.Printf("open-design prices: the kept copy is unusable: %v", err)
	}
}

// keep writes a good answer when it changed (in low-write mode only when
// there is no copy yet), like the model catalogs.
func (s *openDesignPriceStore) keep(body []byte) error {
	if s.path == "" {
		return nil
	}
	old, err := os.ReadFile(s.path)
	if err == nil && (catalogLowWrite.Load() || bytes.Equal(old, body)) {
		return nil
	}
	return writeFileAtomic(s.path, body)
}

// RefreshPrices reads Open-Design's public price list when the last read is
// older than maxAge (0 = now) and installs it for pricing. A failure keeps the
// prices in use. Without a control-plane client it does nothing.
func (c *OpenDesignClient) RefreshPrices(ctx context.Context, maxAge time.Duration) error {
	if c.control == nil {
		return nil
	}
	s := &c.prices
	s.mu.Lock()
	defer s.mu.Unlock()
	if maxAge > 0 && !s.at.IsZero() && time.Since(s.at) < maxAge {
		return nil
	}
	body, err := c.control.publicPrices(ctx)
	if err != nil {
		return fmt.Errorf("open-design prices: %w", err)
	}
	if _, err := pricing.SetOpenDesignPrices(body); err != nil {
		return fmt.Errorf("open-design prices: %w", err)
	}
	s.at = time.Now()
	if err := s.keep(body); err != nil {
		log.Printf("open-design prices: not kept on disk: %v", err)
	}
	return nil
}

// WatchPrices keeps the prices current while active reports an Open-Design
// account: it looks every interval and reads the list when it is due.
func (c *OpenDesignClient) WatchPrices(ctx context.Context, every time.Duration, active func() bool) {
	t := time.NewTicker(every)
	defer t.Stop()
	failing := false
	for {
		if active() {
			err := c.RefreshPrices(ctx, openDesignPricesTTL)
			if err != nil && !failing && ctx.Err() == nil {
				log.Printf("%v (the last known prices stay in use)", err)
			}
			failing = err != nil
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// publicPrices performs the GET without any credential.
func (c *OpenDesignControlClient) publicPrices(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, ControlPlaneTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiURL(openDesignPricesPath), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the price list answered HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return nil, fmt.Errorf("the price list answered with an empty body")
	}
	return body, nil
}

// openDesignPricesFile is where SetCatalogDir keeps the last good answer.
func openDesignPricesFile(dir string) string {
	return filepath.Join(dir, "catalog", "open-design-prices.json")
}
