package upstream

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

func openFixture(t *testing.T, name string) *os.File {
	t.Helper()
	f, err := os.Open("../../testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func decodeFixture(t *testing.T, name string, p config.ProviderKind) *Catalog {
	t.Helper()
	cat, err := DecodeCatalog(openFixture(t, name), p, t.Logf)
	if err != nil {
		t.Fatalf("DecodeCatalog(%s): %v", name, err)
	}
	return cat
}

func byID(cat *Catalog) map[string]CatalogModel {
	m := map[string]CatalogModel{}
	for _, x := range cat.Models {
		m[x.ID] = x
	}
	return m
}

func TestDecodeCatalogV2(t *testing.T) {
	cat := decodeFixture(t, "models_v2.json", config.ProviderOpenCode)
	if len(cat.Models) != 37 {
		t.Fatalf("models=%d, want 37", len(cat.Models))
	}
	if len(cat.Issues) != 0 {
		t.Fatalf("issues=%+v, want none", cat.Issues)
	}
	m := byID(cat)

	flash, ok := m["deepseek-v4.1-flash"]
	if !ok {
		t.Fatal("deepseek-v4.1-flash missing")
	}
	if !flash.Vision {
		t.Error("deepseek-v4.1-flash must be vision")
	}
	if flash.Limit.Context != 1000000 || flash.Limit.Input != 0 || flash.Limit.Output != 384000 {
		t.Errorf("limit=%+v", flash.Limit)
	}
	if got := flash.Efforts; len(got) != 3 || got[0] != "low" || got[1] != "high" || got[2] != "max" {
		t.Errorf("efforts=%v", got)
	}
	if flash.Cost == nil {
		t.Fatal("deepseek-v4.1-flash cost is nil")
	}
	mon0230 := time.Date(2026, 12, 14, 2, 30, 0, 0, time.UTC) // Monday
	mon0500 := time.Date(2026, 12, 14, 5, 0, 0, 0, time.UTC)
	sat0230 := time.Date(2026, 12, 19, 2, 30, 0, 0, time.UTC) // Saturday
	if got := flash.Cost.FactorAt(mon0230); got != 2 {
		t.Errorf("Mon 02:30Z factor=%v, want 2", got)
	}
	if got := flash.Cost.FactorAt(mon0500); got != 1 {
		t.Errorf("Mon 05:00Z factor=%v, want 1", got)
	}
	if got := flash.Cost.FactorAt(sat0230); got != 1 {
		t.Errorf("Sat 02:30Z factor=%v, want 1", got)
	}

	luna, ok := m["gpt-5.6-luna"]
	if !ok {
		t.Fatal("gpt-5.6-luna missing")
	}
	if luna.Limit.Context != 1050000 || luna.Limit.Input != 922000 {
		t.Errorf("gpt-5.6-luna limit=%+v", luna.Limit)
	}
	if luna.Cost == nil || luna.Cost.Input.At(300000).Price != 0.40 {
		t.Errorf("gpt-5.6-luna input above 272k must be 0.40")
	}
	if got := luna.Cost.Input.At(1000).Price; got != 0.20 {
		t.Errorf("gpt-5.6-luna input below threshold=%v, want 0.20", got)
	}
	if got := luna.Cost.Input.CacheWrite; got != 0.25 {
		t.Errorf("cache write shortest TTL=%v, want 0.25 (30m)", got)
	}
	if luna.APIs["responses"].BaseURL == "" {
		t.Error("gpt-5.6-luna responses api missing")
	}
	if luna.Recommended != "responses" {
		t.Errorf("recommended=%q", luna.Recommended)
	}
	if flash.PlanUsage["go"] != 100 {
		t.Errorf("plan usage=%v", flash.PlanUsage)
	}
}

func TestDecodeCatalogTolerant(t *testing.T) {
	cat := decodeFixture(t, "models_v2_bad.json", config.ProviderOpenCode)
	if len(cat.Models) != 2 {
		t.Fatalf("kept=%d, want 2", len(cat.Models))
	}
	if cat.Models[0].ID != "ok-1" || cat.Models[1].ID != "bad-mod" {
		t.Fatalf("ids=%q,%q", cat.Models[0].ID, cat.Models[1].ID)
	}
	// Two skipped entries (bare number, missing id) plus one field issue for
	// "modalities":42 on bad-mod.
	if len(cat.Issues) != 3 {
		t.Fatalf("issues=%+v, want 3", cat.Issues)
	}
	var skipped, field int
	for _, is := range cat.Issues {
		if is.Field == "" {
			skipped++
		} else if is.Field == "modalities" && is.ID == "bad-mod" {
			field++
		}
	}
	if skipped != 2 || field != 1 {
		t.Errorf("skipped=%d field=%d, want 2 and 1 (issues=%+v)", skipped, field, cat.Issues)
	}
	if cat.Models[1].Vision {
		t.Error("bad-mod has a non-object modalities value: Vision must be false")
	}
}

func TestDecodeCatalogOpenDesignFlat(t *testing.T) {
	cat := decodeFixture(t, "opendesign_models.json", config.ProviderOpenDesign)
	m := byID(cat)
	od, ok := m["deepseek-v4.1-flash-1214"]
	if !ok {
		t.Fatal("deepseek-v4.1-flash-1214 missing")
	}
	if !od.Vision {
		t.Error("vision flag not mapped")
	}
	if od.Limit.Context != 1000000 || od.Limit.Output != 384000 {
		t.Errorf("limit=%+v (context_length/max_output_tokens not mapped)", od.Limit)
	}
	if od.OwnedBy != "vela" {
		t.Errorf("owned_by=%q", od.OwnedBy)
	}
	if m["kimi-od-text"].Vision {
		t.Error("kimi-od-text is text-only")
	}
}

func TestDecodeCatalogRejectsNonEnvelope(t *testing.T) {
	if _, err := DecodeCatalog(bytes.NewReader([]byte(`{"object":"list"}`)), config.ProviderOpenCode, nil); err == nil {
		t.Fatal("want error without a data array")
	}
}

func listBody(ids ...string) []byte {
	var b bytes.Buffer
	b.WriteString(`{"object":"list","data":[`)
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"id":"` + id + `"}`)
	}
	b.WriteString(`]}`)
	return b.Bytes()
}

func TestCatalogStoreServesStaleOnError(t *testing.T) {
	s := NewCatalogStore(config.ProviderOpenCode, time.Hour, "", nil)
	ok := func(context.Context) ([]byte, error) { return listBody("a", "b"), nil }
	fail := func(context.Context) ([]byte, error) { return nil, errors.New("boom") }

	if _, err := s.Get(context.Background(), ok); err != nil {
		t.Fatal(err)
	}
	// Expire the cache, then fail the refresh.
	s.mu.Lock()
	s.cur.FetchedAt = time.Now().Add(-2 * time.Hour)
	s.mu.Unlock()

	cat, err := s.Get(context.Background(), fail)
	if err != nil {
		t.Fatalf("Get with a stale catalog available: err=%v", err)
	}
	if !cat.Stale || len(cat.Models) != 2 {
		t.Fatalf("want stale 2-model catalog, got stale=%v models=%d", cat.Stale, len(cat.Models))
	}
	if _, err := s.Refresh(context.Background(), fail); err == nil {
		t.Fatal("Refresh must report the fetch error")
	}
}

func TestCatalogStoreNegativeCache(t *testing.T) {
	s := NewCatalogStore(config.ProviderOpenCode, time.Hour, "", nil)
	var calls atomic.Int32
	fail := func(context.Context) ([]byte, error) {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond)
		return nil, errors.New("down")
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = s.Get(context.Background(), fail)
		}()
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("fetch calls=%d, want 1 (single-flight + negative cache)", n)
	}
}

func TestCatalogStoreNeverSwapsEmpty(t *testing.T) {
	s := NewCatalogStore(config.ProviderOpenCode, time.Hour, "", nil)
	if _, err := s.Get(context.Background(), func(context.Context) ([]byte, error) {
		return listBody("keep-1", "keep-2"), nil
	}); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.cur.FetchedAt = time.Now().Add(-2 * time.Hour)
	s.mu.Unlock()

	cat, err := s.Refresh(context.Background(), func(context.Context) ([]byte, error) {
		return []byte(`{"data":[]}`), nil
	})
	if err == nil {
		t.Fatal("an empty refresh must be an error")
	}
	if cat == nil || len(cat.Models) != 2 || !cat.Stale {
		t.Fatalf("empty refresh replaced the catalog: %+v", cat)
	}
}

func TestCatalogStorePersistAndBoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog", "opencode.json")
	body := listBody("p-1", "p-2")
	s := NewCatalogStore(config.ProviderOpenCode, time.Hour, path, nil)
	if _, err := s.Get(context.Background(), func(context.Context) ([]byte, error) { return body, nil }); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("catalog not persisted: %v", err)
	}
	if !bytes.Equal(onDisk, body) {
		t.Fatal("persisted bytes differ from the fetched body")
	}

	// A new process boots from disk: stale until the first refresh.
	boot := NewCatalogStore(config.ProviderOpenCode, time.Hour, path, nil)
	var calls atomic.Int32
	cat, err := boot.Get(context.Background(), func(context.Context) ([]byte, error) {
		calls.Add(1)
		return nil, errors.New("offline")
	})
	if err != nil {
		t.Fatalf("boot Get: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("boot catalog must refresh first, calls=%d", calls.Load())
	}
	if !cat.Stale || len(cat.Models) != 2 {
		t.Fatalf("boot catalog stale=%v models=%d", cat.Stale, len(cat.Models))
	}
}

// Normal mode writes a catalog file only when its bytes differ.
func TestCatalogNormalModeWritesOnlyChangedBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "catalog", "opencode.json")
	s := NewCatalogStore(config.ProviderOpenCode, time.Hour, path, nil)
	body := listBody("w-1", "w-2")
	if _, err := s.Get(context.Background(), func(context.Context) ([]byte, error) { return body, nil }); err != nil {
		t.Fatal(err)
	}
	old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Refresh(context.Background(), func(context.Context) ([]byte, error) { return body, nil }); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); !fi.ModTime().Equal(old) {
		t.Fatalf("identical bytes rewrote the file (mtime %v)", fi.ModTime())
	}
	changed := listBody("w-1", "w-2", "w-3")
	if _, err := s.Refresh(context.Background(), func(context.Context) ([]byte, error) { return changed, nil }); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); !bytes.Equal(b, changed) {
		t.Fatal("changed bytes were not written")
	}
}

// Low-write mode writes only when no file exists yet.
func TestCatalogLowWriteOnlyWhenNoFile(t *testing.T) {
	SetCatalogLowWrite(true)
	defer SetCatalogLowWrite(false)
	path := filepath.Join(t.TempDir(), "catalog", "opencode.json")
	s := NewCatalogStore(config.ProviderOpenCode, time.Hour, path, nil)
	first := listBody("l-1")
	if _, err := s.Get(context.Background(), func(context.Context) ([]byte, error) { return first, nil }); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(path); err != nil || !bytes.Equal(b, first) {
		t.Fatalf("first fetch must be persisted: %v", err)
	}
	old := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	_ = os.Chtimes(path, old, old)
	second := listBody("l-1", "l-2")
	if _, err := s.Refresh(context.Background(), func(context.Context) ([]byte, error) { return second, nil }); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); !bytes.Equal(b, first) {
		t.Fatal("low-write mode rewrote an existing catalog file")
	}
	if cat, _ := s.Peek(); cat == nil || len(cat.Models) != 2 {
		t.Fatal("low-write mode must still keep the fresh catalog in memory")
	}
}
