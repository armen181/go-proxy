package proxy

import (
	"bytes"
	"errors"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/upstream"
)

// The context guard estimates tokens from the size of the text, on purpose too
// high. The provider's own count (prompt_tokens) shows how much, and that
// depends on what a session is about: source code has more tokens per character
// than prose. So the correction is learned per session; a session without
// enough replies uses the model's.
//
// The cut point follows from the ratio, and a moved cut costs the whole prompt
// cache. The ratio in use therefore changes only when it must (it was too low)
// or when it pays (much more history fits).
const (
	contextRatioMin     = 0.25
	contextRatioMax     = 2.0
	contextRatioSafety  = 1.08
	contextRatioStep    = 0.05   // ratios are rounded up to steps of this
	contextRatioLower   = 0.75   // a lower ratio is used only below this part of the current one
	contextRatioSamples = 4      // replies needed before anything is assumed
	contextRatioWindow  = 8      // the highest of the last replies counts
	contextRatioMinEst  = 20_000 // smaller requests are mostly overhead
	contextRatioKeys    = 4000   // sessions remembered

	contextRetryTighten = 0.65 // cut to this part when "too long" came without a count
)

type contextRatioKey struct{ model, session string }

type contextRatioState struct {
	recent []float64
	seen   int
	used   float64 // the ratio in use; 0 until there are enough replies
}

func (st *contextRatioState) add(obs float64) {
	st.seen++
	st.recent = append(st.recent, min(max(obs, contextRatioMin), contextRatioMax))
	if len(st.recent) > contextRatioWindow {
		st.recent = st.recent[1:]
	}
	top := 0.0
	for _, r := range st.recent {
		top = max(top, r)
	}
	r := min(math.Ceil(top*contextRatioSafety/contextRatioStep-1e-9)*contextRatioStep, contextRatioMax)
	if st.seen >= contextRatioSamples && (r > st.used || r < st.used*contextRatioLower) {
		st.used = r
	}
}

// contextRatio is real tokens per estimated token for the session's next
// request: 1 while too little is known.
func (s *Server) contextRatio(model, session string) float64 {
	if s == nil {
		return 1
	}
	s.ctxRatioMu.Lock()
	defer s.ctxRatioMu.Unlock()
	for _, k := range []contextRatioKey{{model, session}, {model, ""}} {
		if st := s.ctxRatios[k]; st != nil && st.used > 0 {
			return st.used
		}
	}
	if s.opts.Store != nil {
		return s.opts.Store.ContextRatio(model) // learned before the last restart
	}
	return 1
}

// eachContextRatio changes the state of the session and of the model.
func (s *Server) eachContextRatio(model, session string, change func(*contextRatioState)) {
	s.ctxRatioMu.Lock()
	defer s.ctxRatioMu.Unlock()
	if s.ctxRatios == nil || len(s.ctxRatios) > contextRatioKeys {
		s.ctxRatios = map[contextRatioKey]*contextRatioState{}
	}
	keys := []contextRatioKey{{model, ""}}
	if session != "" {
		keys = append(keys, contextRatioKey{model, session})
	}
	for _, k := range keys {
		if s.ctxRatios[k] == nil {
			s.ctxRatios[k] = &contextRatioState{}
		}
		change(s.ctxRatios[k])
	}
	if used := s.ctxRatios[keys[0]].used; used > 0 && s.opts.Store != nil {
		s.opts.Store.SetContextRatio(model, used)
	}
}

// observeContextRatio learns from the provider's token count of a successful
// request that was estimated at the given size.
func (s *Server) observeContextRatio(model, session string, actual, estimated int) {
	if s == nil || actual <= 0 || estimated < contextRatioMinEst {
		return
	}
	s.eachContextRatio(model, session, func(st *contextRatioState) {
		st.add(float64(actual) / float64(estimated))
	})
}

// contextTooLong learns from a request the provider refused as too long, and
// returns the ratio to cut it with. actual is the provider's count (0 when it
// named none: then the request was at least as long as the limit).
func (s *Server) contextTooLong(model, session string, estimated, actual, limit int) float64 {
	need := float64(actual) / float64(estimated) * contextRatioSafety
	if actual <= 0 {
		need = max(s.contextRatio(model, session)/contextRetryTighten, float64(limit)/float64(estimated)*contextRatioSafety)
	}
	need = min(need, contextRatioMax)
	s.eachContextRatio(model, session, func(st *contextRatioState) {
		st.seen = max(st.seen, contextRatioSamples)
		st.add(need / contextRatioSafety)
	})
	return s.contextRatio(model, session)
}

// cutTooLong shortens a request the provider refused as too long: its reply
// limit when that is enough, else its history (then with a truncation). It
// returns no body when nothing could be cut.
func (s *Server) cutTooLong(f *forwardRequest, facts config.Facts, session string, estimated int, err error) ([]byte, *contextTruncation, *contextOverflow, int) {
	var ue *upstream.Error
	if !errors.As(err, &ue) || estimated <= 0 {
		return nil, nil, nil, 0
	}
	limit := contextLimitOf(facts)
	ratio := s.contextTooLong(f.model, session, estimated, tokensInTooLongError(ue, limit), limit)
	enforce := enforceChatContextLimitFactsRatio
	if f.path == "/v1/responses" {
		enforce = enforceResponsesContextLimitFactsRatio
	}
	body, trunc, over, est := enforce(f.body, f.model, facts, ratio)
	if over != nil {
		return nil, nil, over, 0
	}
	body = fitMaxOutput(body, facts, int(float64(est)*ratio))
	if trunc == nil && bytes.Equal(body, f.body) {
		return nil, nil, nil, 0
	}
	return body, trunc, nil, est
}

// hasPictures reports whether a request carries images. Their tokens are not
// related to their size, so such a request teaches nothing. (The quotes of a
// name inside a text are escaped and do not match.)
func hasPictures(body []byte) bool {
	for _, k := range []string{`"image_url"`, `"input_image"`, `"image"`} {
		if bytes.Contains(body, []byte(k)) {
			return true
		}
	}
	return false
}

// isContextLengthError reports whether an upstream failure says that the
// request is longer than the model's context window.
func isContextLengthError(err error) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	var ue *upstream.Error
	if errors.As(err, &ue) {
		text = ue.Type + " " + ue.Message + " " + ue.Raw
	}
	text = strings.ToLower(text)
	for _, s := range []string{"context_length_exceeded", "maximum context length", "context window",
		"context length", "too many tokens", "prompt is too long"} {
		if strings.Contains(text, s) {
			return true
		}
	}
	return false
}

var (
	tokenCounts = regexp.MustCompile(`\b\d{4,8}\b`)
	// promptTokens finds the prompt's own size where the message also counts
	// the reply limit: "716000 in the messages, 384000 in the completion",
	// "716000 + 384000 > 1000000".
	promptTokens = regexp.MustCompile(`\b(\d{4,8})(?: tokens)?(?: in the (?:messages|prompt|input)| \+ \d+ >)`)
)

// tokensInTooLongError is the size of the refused prompt as the provider
// states it, or 0. Such a message also names the limit, which is smaller; a
// single number is the limit alone.
func tokensInTooLongError(e *upstream.Error, limit int) int {
	if m := promptTokens.FindStringSubmatch(e.Message); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	least, most := 0, 0
	for _, m := range tokenCounts.FindAllString(e.Message, -1) {
		n, _ := strconv.Atoi(m)
		if least == 0 || n < least {
			least = n
		}
		most = max(most, n)
	}
	if most == least || most <= limit {
		return 0
	}
	return most
}
