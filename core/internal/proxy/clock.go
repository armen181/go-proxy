package proxy

import (
	"net/http"
	"time"
)

// noteClock compares the clock of this computer with the Date header of an
// answer. Peak hours and quota resets are times of the provider: a wrong clock
// here holds or sends requests at the wrong moment.
func (s *Server) noteClock(date string, asked, answered time.Time) {
	at, err := http.ParseTime(date)
	if err != nil {
		return
	}
	var ahead time.Duration
	switch {
	case at.After(answered):
		ahead = answered.Sub(at)
	case at.Add(time.Second).Before(asked): // Date has no fractions of a second
		ahead = asked.Sub(at) - time.Second
	}
	s.clockOffset.Store(&ahead)
}

// ClockOffset is how far this computer's clock is ahead of the providers'
// (negative: behind). ok is false until a provider has answered.
func (s *Server) ClockOffset() (ahead time.Duration, ok bool) {
	if s == nil {
		return 0, false
	}
	p := s.clockOffset.Load()
	if p == nil {
		return 0, false
	}
	return *p, true
}
