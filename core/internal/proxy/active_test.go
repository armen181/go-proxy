package proxy

import (
	"context"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

func TestActiveRegistryTracksPhasesAndCancel(t *testing.T) {
	s := &Server{active: newActiveRegistry()}
	rec := &store.RequestRecord{Model: "m", SessionID: "s1", UserID: "u1", UserName: "Alice"}
	tr := s.activeBegin(rec)
	if tr == nil {
		t.Fatal("activeBegin returned nil")
	}
	if list := s.ActiveRequests(); len(list) != 1 || list[0].Phase != "preparing" || list[0].Model != "m" {
		t.Fatalf("initial active = %+v", list)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	tr.setCancel(cancel)
	tr.update(func(a *ActiveRequest) {
		a.Phase = "streaming"
		a.Detail = "x"
	})
	first := s.ActiveRequests()[0].Time.Add(123 * time.Millisecond)
	tr.addOutput(200, first)
	tr.addOutput(200, first.Add(2*time.Second))
	act, ok := s.ActiveRequest(tr.id)
	if !ok || act.Phase != "streaming" || act.FirstTokenMS != 123 || act.OutputTokens != 100 || act.SpeedTPS != 50 {
		t.Fatalf("after output = %+v, ok=%v", act, ok)
	}
	// The answer can start before the whole request is written.
	tr.sent()
	if act, _ := s.ActiveRequest(tr.id); act.Phase != "streaming" {
		t.Fatalf("phase %q while the answer arrives", act.Phase)
	}
	if !s.CancelActive(tr.id) {
		t.Fatal("CancelActive returned false")
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("context was not cancelled")
	}
	tr.end()
	if _, ok := s.ActiveRequest(tr.id); ok {
		t.Fatal("request still active after end")
	}
}
