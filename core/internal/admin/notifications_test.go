package admin

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goproxy/goproxy-core/internal/notify"
)

func TestEventsHistoryEndpoint(t *testing.T) {
	srv, _, _, _, _, _ := buildAdmin(t)
	hist := notify.NewHistory(50)
	hist.Add(notify.Entry{Type: "all.limited", Title: "All accounts limited", Message: "x", Severity: "error"})
	hist.Add(notify.Entry{Type: "machine.job", Title: "Remote PC job done", Message: "ok"})
	srv.opts.Notifications = hist
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	resp := authReq(t, http.MethodGet, ts.URL+"/api/events/history?limit=1", testToken, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var out struct {
		Events []notify.Entry `json:"events"`
	}
	if err := decodeJSONResp(resp, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Events) != 1 || out.Events[0].Title != "Remote PC job done" {
		t.Fatalf("events = %+v", out.Events)
	}
}
