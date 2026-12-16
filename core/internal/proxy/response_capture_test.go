package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
)

// TestResponseCapturePutEvictsOldestHalf: once the ring passes its cap, the
// oldest half is dropped and the newest entries stay retrievable.
func TestResponseCapturePutEvictsOldestHalf(t *testing.T) {
	rc := NewResponseCapture()
	for i := 0; i < responseCaptureRingSize; i++ {
		rc.Put(CapturedResponse{ID: fmt.Sprintf("r%d", i), Status: 200})
	}
	if len(rc.ring) != responseCaptureRingSize {
		t.Fatalf("ring len = %d before overflow, want %d", len(rc.ring), responseCaptureRingSize)
	}
	if _, ok := rc.Get("r0"); !ok {
		t.Fatal("oldest entry evicted before the ring was full")
	}

	// The 129th entry pushes the ring past its cap: entries 0..63 go.
	rc.Put(CapturedResponse{ID: "r128", Status: 200})
	for i := 0; i < 64; i++ {
		if _, ok := rc.Get(fmt.Sprintf("r%d", i)); ok {
			t.Errorf("r%d still present after eviction, want it dropped", i)
		}
	}
	for _, id := range []string{"r64", "r100", "r128"} {
		if _, ok := rc.Get(id); !ok {
			t.Errorf("%s missing after eviction, want it kept", id)
		}
	}
	if len(rc.ring) > responseCaptureRingSize {
		t.Errorf("ring len = %d, want at most %d", len(rc.ring), responseCaptureRingSize)
	}
	if len(rc.index) != len(rc.ring) {
		t.Errorf("index has %d entries for a ring of %d; compaction must rebuild it", len(rc.index), len(rc.ring))
	}
}

// TestResponseCapturePutBoundsLongRuns: the ring never grows past its cap no
// matter how many responses are put, and the latest one is always readable.
func TestResponseCapturePutBoundsLongRuns(t *testing.T) {
	rc := NewResponseCapture()
	for i := 0; i < 5*responseCaptureRingSize; i++ {
		id := fmt.Sprintf("r%d", i)
		rc.Put(CapturedResponse{ID: id, Status: 200})
		if len(rc.ring) > responseCaptureRingSize {
			t.Fatalf("after %d puts ring len = %d, cap is %d", i+1, len(rc.ring), responseCaptureRingSize)
		}
		if got, ok := rc.Get(id); !ok || got.ID != id {
			t.Fatalf("latest entry %s not readable right after Put", id)
		}
	}
}

// TestResponseCapturePutReplacesSameID: a second Put with the same id wins, and
// the replaced slot no longer answers Get.
func TestResponseCapturePutReplacesSameID(t *testing.T) {
	rc := NewResponseCapture()
	rc.Put(CapturedResponse{ID: "dup", Status: 500})
	rc.Put(CapturedResponse{ID: "other", Status: 200})
	rc.Put(CapturedResponse{ID: "dup", Status: 201})

	got, ok := rc.Get("dup")
	if !ok {
		t.Fatal("dup not found")
	}
	if got.Status != 201 {
		t.Errorf("Get(dup).Status = %d, want the latest 201", got.Status)
	}
	if other, ok := rc.Get("other"); !ok || other.Status != 200 {
		t.Errorf("Get(other) = %+v, %v; the replacement must not disturb other entries", other, ok)
	}
}

// TestResponseCaptureNilAndEmptyIDs: a nil ring and an empty id are no-ops.
func TestResponseCaptureNilAndEmptyIDs(t *testing.T) {
	var nilRC *ResponseCapture
	nilRC.Put(CapturedResponse{ID: "x"})
	if _, ok := nilRC.Get("x"); ok {
		t.Error("nil ring returned an entry")
	}

	rc := NewResponseCapture()
	if _, ok := rc.Get(""); ok {
		t.Error("empty id returned an entry")
	}
}

// captureTestServer builds a server whose live settings are cfg.
func captureTestServer(cfg *config.Config) *Server {
	return &Server{
		opts:      Options{Live: func() *config.Config { return cfg }},
		Responses: NewResponseCapture(),
	}
}

// TestCaptureResponseRedactsBeforeStoring: with redaction on, the stored body
// carries the redacted text, never the secret.
func TestCaptureResponseRedactsBeforeStoring(t *testing.T) {
	cfg := config.New()
	cfg.Settings.CaptureResponses = true
	cfg.Settings.RedactEnabled = true
	cfg.Settings.RedactPatterns = []string{"hunter2"}
	s := captureTestServer(cfg)

	s.captureResponse("req-1", http.StatusOK, "application/json", []byte(`{"msg":"my password is hunter2"}`), false)

	got, ok := s.Responses.Get("req-1")
	if !ok {
		t.Fatal("response not captured")
	}
	if strings.Contains(string(got.Body), "hunter2") {
		t.Errorf("stored body still contains the secret: %s", got.Body)
	}
	if !strings.Contains(string(got.Body), "my password is") {
		t.Errorf("redaction removed more than the secret: %s", got.Body)
	}
	if got.Status != http.StatusOK || got.ContentType != "application/json" {
		t.Errorf("metadata = %d %q, want 200 application/json", got.Status, got.ContentType)
	}
}

// TestCaptureResponseSkipsWhenDisabledOrEmpty: capture is off unless the live
// setting is on, and an empty id or body is never stored.
func TestCaptureResponseSkipsWhenDisabledOrEmpty(t *testing.T) {
	cfg := config.New()
	cfg.Settings.CaptureResponses = false
	s := captureTestServer(cfg)
	s.captureResponse("req-off", 200, "text/plain", []byte("body"), false)
	if _, ok := s.Responses.Get("req-off"); ok {
		t.Error("response stored while CaptureResponses is off")
	}

	cfg.Settings.CaptureResponses = true
	s.captureResponse("", 200, "text/plain", []byte("body"), false)
	s.captureResponse("req-empty", 200, "text/plain", nil, false)
	if _, ok := s.Responses.Get("req-empty"); ok {
		t.Error("empty body stored")
	}
}

// TestRespTeeWriterCapsCapturedBody: the client gets every byte, but the
// captured copy stops at the per-response cap and is marked truncated.
func TestRespTeeWriterCapsCapturedBody(t *testing.T) {
	rec := httptest.NewRecorder()
	w := &respTeeWriter{ResponseWriter: rec}
	chunk := strings.Repeat("x", 64<<10)
	total := 0
	for total < responseCaptureMax+(128<<10) {
		n, err := w.Write([]byte(chunk))
		if err != nil || n != len(chunk) {
			t.Fatalf("Write returned %d, %v", n, err)
		}
		total += n
	}

	if len(w.body) != responseCaptureMax {
		t.Errorf("captured %d bytes, want the cap %d", len(w.body), responseCaptureMax)
	}
	if !w.truncated {
		t.Error("oversized response not marked truncated")
	}
	if rec.Body.Len() != total {
		t.Errorf("client received %d bytes, want all %d", rec.Body.Len(), total)
	}
}
