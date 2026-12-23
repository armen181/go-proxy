package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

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
