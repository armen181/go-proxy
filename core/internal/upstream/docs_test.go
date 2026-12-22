package upstream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// docsFixture reads the saved live docs HTML.
func docsFixture(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "go-docs.html"))
	if err != nil {
		t.Fatalf("read go-docs.html: %v", err)
	}
	return data
}

func TestParseGoDocsPricingTiers(t *testing.T) {
	docs, err := parseGoDocs(docsFixture(t))
	if err != nil {
		t.Fatalf("parseGoDocs: %v", err)
	}
	if len(docs.Models) < 20 {
		t.Fatalf("models = %d, want >= 20", len(docs.Models))
	}

	// deepseek-v4-flash: Peak + Off-Peak tiers (docs order).
	flash, ok := docs.Models["deepseek-v4-flash"]
	if !ok {
		t.Fatalf("deepseek-v4-flash missing from docs")
	}
	if len(flash.Tiers) != 2 {
		t.Fatalf("deepseek-v4-flash tiers = %d, want 2", len(flash.Tiers))
	}
	if flash.Tiers[0].Label != "Off-Peak" || flash.Tiers[1].Label != "Peak" {
		t.Fatalf("deepseek-v4-flash tier labels = %q, %q", flash.Tiers[0].Label, flash.Tiers[1].Label)
	}
	if flash.Tiers[0].In != 0.22 || flash.Tiers[0].Out != 0.66 || flash.Tiers[0].CacheRead != 0.007 {
		t.Fatalf("flash Off-Peak = %+v", flash.Tiers[0])
	}
	if flash.Tiers[1].In != 0.44 || flash.Tiers[1].Out != 1.32 {
		t.Fatalf("flash Peak = %+v", flash.Tiers[1])
	}

	// gpt-5.6-luna: ≤/> 272K tiers.
	luna, ok := docs.Models["gpt-5.6-luna"]
	if !ok {
		t.Fatalf("gpt-5.6-luna missing")
	}
	if len(luna.Tiers) != 2 {
		t.Fatalf("luna tiers = %d, want 2", len(luna.Tiers))
	}
	if !containsLabel(luna.Tiers, "≤ 272K tokens") || !containsLabel(luna.Tiers, "> 272K tokens") {
		t.Fatalf("luna tier labels = %+v", luna.Tiers)
	}

	// qwen3.7-plus: ≤/> 256K tiers.
	qwen, ok := docs.Models["qwen3.7-plus"]
	if !ok {
		t.Fatalf("qwen3.7-plus missing")
	}
	if len(qwen.Tiers) != 2 {
		t.Fatalf("qwen3.7-plus tiers = %d, want 2", len(qwen.Tiers))
	}
	if qwen.Tiers[0].In != 0.40 || qwen.Tiers[1].In != 1.20 {
		t.Fatalf("qwen3.7-plus tiers = %+v", qwen.Tiers)
	}

	// kimi-k2.7-code normalized id from "Kimi K2.7 Code".
	if _, ok := docs.Models["kimi-k2.7-code"]; !ok {
		t.Fatalf("kimi-k2.7-code missing (normalization failed)")
	}
}

func TestParseGoDocsEndpoints(t *testing.T) {
	docs, err := parseGoDocs(docsFixture(t))
	if err != nil {
		t.Fatalf("parseGoDocs: %v", err)
	}

	grok := docs.Models["grok-4.5"]
	if grok.SDKPackage != "@ai-sdk/openai" || !strings.Contains(grok.Endpoint, "/v1/responses") {
		t.Fatalf("grok-4.5 endpoint info = %+v", grok)
	}
	if grok.Protocol != "responses" {
		t.Fatalf("grok-4.5 protocol = %q", grok.Protocol)
	}

	mm := docs.Models["minimax-m3"]
	if mm.SDKPackage != "@ai-sdk/anthropic" || !strings.Contains(mm.Endpoint, "/v1/messages") {
		t.Fatalf("minimax-m3 endpoint info = %+v", mm)
	}
	if mm.Protocol != "messages" {
		t.Fatalf("minimax-m3 protocol = %q", mm.Protocol)
	}

	glm := docs.Models["glm-5.3"]
	if glm.SDKPackage != "@ai-sdk/openai-compatible" || !strings.Contains(glm.Endpoint, "/v1/chat/completions") {
		t.Fatalf("glm-5.3 endpoint info = %+v", glm)
	}
	if glm.Protocol != "chat" {
		t.Fatalf("glm-5.3 protocol = %q", glm.Protocol)
	}
}

func TestParseGoDocsMiMoNormalization(t *testing.T) {
	// The docs endpoint table lists the display name as "MiMo-V2.5" while the
	// id is "mimo-v2.5". The pricing table name is "MiMo V2.5". Both must
	// land on the same model id.
	docs, err := parseGoDocs(docsFixture(t))
	if err != nil {
		t.Fatalf("parseGoDocs: %v", err)
	}
	mimo, ok := docs.Models["mimo-v2.5"]
	if !ok {
		t.Fatalf("mimo-v2.5 missing")
	}
	if len(mimo.Tiers) != 1 {
		t.Fatalf("mimo-v2.5 tiers = %d, want 1", len(mimo.Tiers))
	}
	if mimo.Tiers[0].In != 0.14 {
		t.Fatalf("mimo-v2.5 in = %v", mimo.Tiers[0].In)
	}
	if mimo.SDKPackage != "@ai-sdk/openai-compatible" {
		t.Fatalf("mimo-v2.5 sdk = %q", mimo.SDKPackage)
	}
}

func TestParseGoDocsCounts(t *testing.T) {
	// Table 1 has 25 data rows (including tier rows); table 2 has 20. The
	// counts come from the live page fetched into testdata/go-docs.html.
	html := string(docsFixture(t))
	priceRows := extractRows(priceTable(t, html, "Cached Read"))
	if len(priceRows) != 25 {
		t.Fatalf("pricing rows = %d, want 25", len(priceRows))
	}
	epRows := extractRows(epTable(t, html))
	if len(epRows) != 20 {
		t.Fatalf("endpoint rows = %d, want 20", len(epRows))
	}
}

func TestForceGoDocsFromServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(docsFixture(t))
	}))
	defer srv.Close()

	old := DocsURL()
	SetDocsURL(srv.URL)
	defer func() { SetDocsURL(old) }()

	c := New("http://unused")
	docs, err := c.ForceGoDocs(context.Background())
	if err != nil {
		t.Fatalf("ForceGoDocs: %v", err)
	}
	if _, ok := docs.Models["deepseek-v4-flash"]; !ok {
		t.Fatalf("catalog missing deepseek-v4-flash after fetch")
	}
	if _, ok := docs.Models["grok-4.5"]; !ok {
		t.Fatalf("catalog missing grok-4.5 after fetch")
	}
}

func containsLabel(tiers []PriceTier, label string) bool {
	for _, t := range tiers {
		if t.Label == label {
			return true
		}
	}
	return false
}

func priceTable(t *testing.T, html, header string) string {
	t.Helper()
	table, ok := findTable(html, header)
	if !ok {
		t.Fatalf("table with header %q not found", header)
	}
	return table
}

func epTable(t *testing.T, html string) string {
	t.Helper()
	table, ok := findTable(html, "AI SDK Package")
	if !ok {
		t.Fatalf("endpoints table not found")
	}
	return table
}

func TestDocsServesStaleOnError(t *testing.T) {
	ResetGoDocsCacheForTest()
	defer ResetGoDocsCacheForTest()

	var ok atomic.Bool
	ok.Store(true)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if !ok.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write(docsFixture(t))
	}))
	defer srv.Close()
	old := DocsURL()
	SetDocsURL(srv.URL)
	defer func() { SetDocsURL(old) }()

	c := New("http://unused")
	if _, err := c.GoDocs(context.Background()); err != nil {
		t.Fatalf("first GoDocs: %v", err)
	}

	// Expire the cache, then make the page fail.
	docsMu.Lock()
	docsAt = time.Now().Add(-25 * time.Hour)
	docsMu.Unlock()
	ok.Store(false)

	docs, err := c.GoDocs(context.Background())
	if err != nil || docs == nil || len(docs.Models) == 0 {
		t.Fatalf("GoDocs on failed refresh: docs=%v err=%v, want the stale catalog", docs != nil, err)
	}

	// Negative cache: calls during the back-off window do not hit the page.
	before := hits.Load()
	for i := 0; i < 5; i++ {
		if _, err := c.GoDocs(context.Background()); err != nil {
			t.Fatalf("GoDocs during back-off: %v", err)
		}
	}
	if n := hits.Load() - before; n != 0 {
		t.Fatalf("page fetched %d times during back-off, want 0", n)
	}
}

// A fetch that ends after the docs address changed belongs to the old address:
// it neither fills the cache nor answers a request for the new one.
func TestDocsFromAnOldAddressAreDropped(t *testing.T) {
	old := DocsURL()
	ResetGoDocsCacheForTest()
	t.Cleanup(func() { SetDocsURL(old); ResetGoDocsCacheForTest() })
	fixture := docsFixture(t)
	asked, release := make(chan struct{}), make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(asked)
		<-release
		_, _ = w.Write(fixture)
	}))
	defer slow.Close()
	SetDocsURL(slow.URL)
	client, ended := &Client{}, make(chan struct{})
	go func() {
		defer close(ended)
		_, _ = client.GoDocs(context.Background())
	}()
	<-asked

	gone := httptest.NewServer(http.NotFoundHandler())
	defer gone.Close()
	SetDocsURL(gone.URL)
	ResetGoDocsCacheForTest()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if docs, err := client.GoDocs(ctx); docs != nil || err == nil || ctx.Err() != nil {
		t.Errorf("the new address answers 404, but got %v, %v", docs != nil, err)
	}
	close(release)
	<-ended
	if CachedGoDocs() != nil {
		t.Error("the old address filled the cache")
	}
}
