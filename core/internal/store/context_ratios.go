package store

import "maps"

// SetContextRatio remembers what the context guard learned about a model: real
// tokens per estimated token. It is written with the next state.
func (s *Store) SetContextRatio(model string, ratio float64) {
	s.ratioMu.Lock()
	defer s.ratioMu.Unlock()
	if s.ratios[model] == ratio {
		return
	}
	if s.ratios == nil || len(s.ratios) >= 500 { // model names come from clients
		s.ratios = map[string]float64{}
	}
	s.ratios[model] = ratio
}

// SetContextRatios puts back what an earlier run learned.
func (s *Store) SetContextRatios(m map[string]float64) {
	for model, ratio := range m {
		if ratio > 0 {
			s.SetContextRatio(model, ratio)
		}
	}
}

// ContextRatio is the remembered ratio of a model, 1 when there is none.
func (s *Store) ContextRatio(model string) float64 {
	s.ratioMu.Lock()
	defer s.ratioMu.Unlock()
	if r := s.ratios[model]; r > 0 {
		return r
	}
	return 1
}

// contextRatios is a copy for the state file (nil when empty).
func (s *Store) contextRatios() map[string]float64 {
	s.ratioMu.Lock()
	defer s.ratioMu.Unlock()
	if len(s.ratios) == 0 {
		return nil
	}
	return maps.Clone(s.ratios)
}
