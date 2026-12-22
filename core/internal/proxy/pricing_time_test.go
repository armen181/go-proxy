package proxy

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/peak"
	"github.com/goproxy/goproxy-core/internal/pricing"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// A request held across a peak boundary is priced at the time it was actually
// sent, not at arrival.
func TestChargedCostUsesSendTime(t *testing.T) {
	pr := pricing.Pricer{Prices: config.DefaultPriceTable(), Peak: peak.DeepSeek()}
	tok := store.Tokens{Input: 1_000_000, Cached: 800_000, Output: 100_000}
	peakTime := time.Date(2026, 12, 15, 7, 0, 0, 0, time.UTC)
	offPeak := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	// Arrived in peak, sent after it: off-peak price.
	if got := chargedCost(pr, config.ProviderOpenCode, "deepseek-v4.1-flash", tok, peakTime, offPeak, nil); math.Abs(got-0.0924) > 1e-9 {
		t.Fatalf("peak arrival, off-peak send: cost %v, want 0.0924", got)
	}
	// Arrived off-peak, sent in peak: peak price.
	if got := chargedCost(pr, config.ProviderOpenCode, "deepseek-v4.1-flash", tok, offPeak, peakTime, nil); math.Abs(got-0.1824) > 1e-9 {
		t.Fatalf("off-peak arrival, peak send: cost %v, want 0.1824", got)
	}
	// No send time recorded: arrival time is the fallback.
	if got := chargedCost(pr, config.ProviderOpenCode, "deepseek-v4.1-flash", tok, peakTime, time.Time{}, nil); math.Abs(got-0.1824) > 1e-9 {
		t.Fatalf("no send time: cost %v, want 0.1824", got)
	}
}

// forwardWithRetryMethod reports when the winning attempt was sent.
func TestForwardRetryReportsSendTime(t *testing.T) {
	fake, _, _ := keyedFake(t, map[string]fakeReply{
		"sk-test-od1": {Status: 200, Body: okChat},
	})
	h := newFailoverHarness(t, []config.Account{odAccount("od1")}, odWire(fake.URL))
	before := time.Now()
	rec := httptest.NewRecorder()
	f := &forwardRequest{body: []byte(chatReq), path: "/v1/chat/completions", method: http.MethodPost, style: upstream.AuthBearer,
		candidates: []string{"od1"}, model: "deepseek-v4.1-flash", home: config.ProviderOpenDesign}
	status, _, err, _ := h.srv.forwardWithRetryMethod(context.Background(), rec, f)
	tries, sentAt := f.tries, f.sentAt
	if status != 200 || err != nil {
		t.Fatalf("forward: status=%d err=%v", status, err)
	}
	if len(tries) != 1 || tries[0].AccountID != "od1" || tries[0].Status != 200 {
		t.Fatalf("tries = %+v, want one successful od1 try", tries)
	}
	if sentAt.Before(before) || sentAt.After(time.Now()) {
		t.Fatalf("sentAt = %v, want between %v and now", sentAt, before)
	}
}
