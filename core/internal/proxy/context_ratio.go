package proxy

import (
	"errors"
	"strings"

	"github.com/goproxy/goproxy-core/internal/upstream"
)

// Learned estimator correction per model. The context guard deliberately
// over-counts (JSON framing + chars/4); the upstream's reported prompt_tokens
// tells us the real ratio. We keep an average and add a safety margin, so a
// few unusual requests cannot make the guard under-count.
const (
	contextRatioMin       = 0.25
	contextRatioMax       = 1.25
	contextRatioSafety    = 1.08
	contextRatioSmoothing = 0.25 // weight of a new observation
	contextRetryTighten   = 0.65 // budget multiplier after an upstream context-length 400
)

type contextRatioState struct {
	value   float64
	samples int
}

func (s *Server) contextRatio(model string) float64 {
	if s == nil {
		return 1
	}
	s.ctxRatioMu.Lock()
	st := s.ctxRatios[model]
	var raw float64
	if st != nil {
		raw = st.value
	}
	s.ctxRatioMu.Unlock()
	if raw == 0 {
		return 1
	}
	r := raw * contextRatioSafety
	if r < contextRatioMin {
		r = contextRatioMin
	}
	if r > contextRatioMax {
		r = contextRatioMax
	}
	return r
}

// observeContextRatio updates the model's real-token / estimated-token ratio
// from one reported successful response.
func (s *Server) observeContextRatio(model string, actual, estimated int) {
	if s == nil || actual <= 0 || estimated <= 0 {
		return
	}
	obs := float64(actual) / float64(estimated)
	if obs < contextRatioMin {
		obs = contextRatioMin
	}
	if obs > contextRatioMax {
		obs = contextRatioMax
	}
	s.ctxRatioMu.Lock()
	defer s.ctxRatioMu.Unlock()
	if s.ctxRatios == nil {
		s.ctxRatios = make(map[string]*contextRatioState)
	}
	st := s.ctxRatios[model]
	if st == nil {
		s.ctxRatios[model] = &contextRatioState{value: obs, samples: 1}
		return
	}
	if st.samples < 4 {
		st.value = (st.value*float64(st.samples) + obs) / float64(st.samples+1)
	} else {
		st.value = st.value*(1-contextRatioSmoothing) + obs*contextRatioSmoothing
	}
	st.samples++
}

// isContextLengthError reports whether an upstream failure is its
// context-window 400 (the guard's estimate was too optimistic).
func isContextLengthError(err error) bool {
	if err == nil {
		return false
	}
	var ue *upstream.Error
	if errors.As(err, &ue) {
		text := strings.ToLower(ue.Type + " " + ue.Message + " " + ue.Raw)
		return strings.Contains(text, "context_length_exceeded") ||
			strings.Contains(text, "maximum context length") ||
			strings.Contains(text, "context window") ||
			strings.Contains(text, "context length") ||
			strings.Contains(text, "too many tokens")
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "context_length_exceeded") ||
		strings.Contains(text, "maximum context length") ||
		strings.Contains(text, "context window") ||
		strings.Contains(text, "too many tokens")
}
