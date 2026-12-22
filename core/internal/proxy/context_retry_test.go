package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// strictFake is a provider that counts one token per perToken bytes of the body and
// refuses more than window of them, like the real ones.
func strictFake(t *testing.T, window int, perToken *float64, message func(real int) string) (*httptest.Server, *[]int) {
	t.Helper()
	calls := &[]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		b, _ := io.ReadAll(r.Body)
		real := int(float64(len(b)) / *perToken)
		*calls = append(*calls, real)
		w.Header().Set("Content-Type", "application/json")
		if real > window {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"type": "invalid_request_error", "message": message(real)}})
			return
		}
		_, _ = io.WriteString(w, strings.Replace(okChat, `"prompt_tokens":3`, fmt.Sprintf(`"prompt_tokens":%d`, real), 1))
	}))
	t.Cleanup(srv.Close)
	return srv, calls
}

func withCount(real int) string {
	return fmt.Sprintf("This model's maximum context length is 262144 tokens. However, you requested %d tokens.", real)
}

func longChat(turns, size int) string {
	var m map[string]any
	_ = json.Unmarshal(buildBigChatHistory(turns, size), &m)
	m["model"] = "kimi-k2.6"
	b, _ := json.Marshal(m)
	return string(b)
}

// GoProxy's estimate can be too low. Then the provider's "too long" is not
// passed on: the history is cut tighter and sent once more, and the client
// gets one answer.
func TestTooLongIsCutTighterAndSentAgain(t *testing.T) {
	limit := contextLimitOf(config.FactsFor(config.ProviderOpenCode, "kimi-k2.6"))
	if limit < 100_000 || limit > 300_000 {
		t.Fatalf("window of kimi-k2.6 = %d, the test needs another model", limit)
	}
	for name, msg := range map[string]func(int) string{
		"with the token count": withCount,
		"without a count":      func(int) string { return "Input exceeds the context window of this model." },
		"anthropic wording":    func(n int) string { return fmt.Sprintf("prompt is too long: %d tokens > %d maximum", n, limit) },
	} {
		t.Run(name, func(t *testing.T) {
			per := 2.6 // more tokens than the estimate of 1 per 4 bytes
			srv, calls := strictFake(t, limit, &per, msg)
			h, st := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
			body := longChat(170, 4000)
			status, reply, _ := h.post(t, "/opencode-go/v1/chat/completions", body)
			if status != 200 || !json.Valid([]byte(reply)) || !strings.Contains(reply, "hello") {
				t.Fatalf("status %d reply %.300s; want the answer after a second try (calls %v)", status, reply, *calls)
			}
			if len(*calls) != 2 || (*calls)[1] > limit || (*calls)[1] < limit/3 {
				t.Errorf("provider saw %v tokens, want a second call below %d that keeps most of the history", *calls, limit)
			}
			rec := waitRecord(t, st)
			if rec.Error != "" || rec.ContextGuard == nil || !rec.ContextGuard.Retried || len(rec.Tries) != 2 || rec.Tries[0].Status != 400 {
				t.Errorf("record error %q, guard %+v, tries %+v", rec.Error, rec.ContextGuard, rec.Tries)
			}
			// The next turn is cut right at once.
			if status, _, _ := h.post(t, "/opencode-go/v1/chat/completions", body); status != 200 || len(*calls) != 3 {
				t.Errorf("next turn: status %d after %d calls in all, want 200 after 3", status, len(*calls))
			}
		})
	}
}

// A provider that refuses the shorter request too is not asked again and
// again: its error goes out.
func TestTooLongTwiceIsReported(t *testing.T) {
	per := 2.6
	srv, calls := strictFake(t, 1000, &per, withCount)
	h, _ := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
	status, reply, _ := h.post(t, "/opencode-go/v1/chat/completions", longChat(170, 4000))
	if status != http.StatusBadRequest || !json.Valid([]byte(reply)) || !strings.Contains(reply, "maximum context length") || len(*calls) != 2 {
		t.Errorf("status %d after %d calls, reply %.300s; want the provider's error after 2", status, len(*calls), reply)
	}
}

// A single turn that is too long cannot be cut; the client gets one error it
// can read.
func TestTooLongThatCannotBeCutIsReported(t *testing.T) {
	per := 1.0
	srv, calls := strictFake(t, 200_000, &per, withCount)
	h, _ := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
	status, reply, _ := h.post(t, "/opencode-go/v1/chat/completions",
		`{"model":"kimi-k2.6","messages":[{"role":"user","content":"`+strings.Repeat("word ", 100_000)+`"}]}`)
	if status != http.StatusBadRequest || !json.Valid([]byte(reply)) || !strings.Contains(reply, "context") || len(*calls) != 1 {
		t.Errorf("status %d after %d calls, reply %.300s", status, len(*calls), reply)
	}
}

func TestTokensInTooLongError(t *testing.T) {
	for msg, want := range map[string]int{
		withCount(1722542): 1722542,
		"prompt is too long: 213462 tokens > 200000 maximum":                                                                213462,
		"maximum context length is 131072 tokens, however you requested 140000 tokens (132000 in your prompt; 8000 for...)": 140000,
		"Input exceeds the context window of this model. request 20261223101502123":                                         0,
		"maximum context length is 262144 tokens":                                                                           0,
		"maximum context length is 65536 tokens, you requested 70000":                                                       0,
	} {
		if got := tokensInTooLongError(&upstream.Error{StatusCode: 400, Message: msg}, 131072); got != want {
			t.Errorf("%q: %d, want %d", msg, got, want)
		}
	}
	for _, msg := range []string{"prompt is too long: 213462 tokens > 200000 maximum", "Your input exceeds the context window"} {
		if !isContextLengthError(errors.New(msg)) {
			t.Errorf("not recognized: %q", msg)
		}
	}
}

const est = 100_000 // an estimate large enough to learn from

func learn(s *Server, session string, ratios ...float64) {
	for _, r := range ratios {
		s.observeContextRatio("m", session, int(r*est), est)
	}
}

// Nothing is assumed from a few replies, and small requests teach nothing.
func TestContextRatioNeedsSamples(t *testing.T) {
	s := &Server{}
	learn(s, "a", 0.5, 0.5, 0.5)
	if got := s.contextRatio("m", "a"); got != 1 {
		t.Errorf("ratio after 3 samples = %v, want 1", got)
	}
	learn(s, "a", 0.5)
	if got := s.contextRatio("m", "a"); got < 0.54 || got > 0.6 {
		t.Errorf("ratio after 4 samples = %v, want 0.5 and a margin", got)
	}
	for range 20 {
		s.observeContextRatio("n", "a", 100, 1000)
	}
	if got := s.contextRatio("n", "a"); got != 1 {
		t.Errorf("ratio learned from small requests = %v, want 1", got)
	}
}

// One session's plain text does not loosen the cut of another session's dense
// code, and one high reading counts at once.
func TestContextRatioIsPerSessionAndRisesAtOnce(t *testing.T) {
	s := &Server{}
	learn(s, "code", 1.1, 1.1, 1.1, 1.1)
	learn(s, "text", 0.4, 0.4, 0.4, 0.4, 0.4, 0.4, 0.4, 0.4, 0.4, 0.4)
	if got := s.contextRatio("m", "code"); got < 1.1 {
		t.Errorf("code session's ratio = %v after another session's replies, want at least 1.1", got)
	}
	if got := s.contextRatio("m", "text"); got > 0.5 {
		t.Errorf("text session's ratio = %v, want about 0.45", got)
	}
	learn(s, "text", 0.5)
	if got := s.contextRatio("m", "text"); got < 0.5 {
		t.Errorf("ratio after one reading of 0.5 = %v, want at least that", got)
	}
}

// The ratio, and with it the cut, stays the same while readings only wobble:
// each move of the cut costs the whole prompt cache.
func TestContextRatioIsStable(t *testing.T) {
	s := &Server{}
	rng := rand.New(rand.NewPCG(1, 2))
	moves, last := 0, 0.0
	for i := range 300 {
		learn(s, "a", 0.6*(1+0.2*(rng.Float64()-0.5)))
		if r := s.contextRatio("m", "a"); i > 10 && r != last {
			moves++
			last = r
		} else {
			last = r
		}
	}
	if moves > 2 {
		t.Errorf("the ratio moved %d times in 290 turns with ±10%% noise, want at most 2", moves)
	}
}

// The provider's own count of a request that was too long is worth more than
// GoProxy's estimate, for this session and for new ones.
func TestTooLongTeachesTheRatio(t *testing.T) {
	s := &Server{}
	learn(s, "a", 0.4, 0.4, 0.4, 0.4)
	if got := s.contextTooLong("m", "a", est, 130_000, 100_000); got < 1.3 || got > 1.5 {
		t.Errorf("ratio = %v, want 1.3 and a margin", got)
	}
	if got := s.contextRatio("m", "new"); got < 1.3 {
		t.Errorf("a new session starts with %v, want at least 1.3", got)
	}
	// Without a count the request was at least as long as the window.
	if got := s.contextTooLong("k", "a", est, 0, 100_000); got < 1/contextRetryTighten {
		t.Errorf("ratio without a count = %v, want at least %v", got, 1/contextRetryTighten)
	}
}

// Pictures cost far fewer tokens than the estimate says; a request with one
// teaches nothing.
func TestRequestsWithPicturesTeachNothing(t *testing.T) {
	per := 40.0
	srv, _ := strictFake(t, 1<<30, &per, withCount)
	h, _ := replyHarness(t, []config.Account{ocAccount("oc1")}, srv.URL)
	text := longChat(60, 4000)
	picture := strings.Replace(text, `"content":"question 0"`,
		`"content":[{"type":"text","text":"question 0"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]`, 1)
	if picture == text {
		t.Fatal("fixture has no picture")
	}
	for range 5 {
		h.post(t, "/opencode-go/v1/chat/completions", picture)
	}
	if got := h.srv.contextRatio("kimi-k2.6", ""); got != 1 {
		t.Errorf("ratio learned from pictures = %v, want 1", got)
	}
	for range 5 {
		h.post(t, "/opencode-go/v1/chat/completions", text)
	}
	if got := h.srv.contextRatio("kimi-k2.6", ""); got >= 0.9 {
		t.Errorf("ratio learned from text = %v, want a low one", got)
	}
}
