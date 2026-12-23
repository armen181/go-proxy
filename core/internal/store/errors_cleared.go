package store

import "time"

// SetErrorsClearedAt sets the operator's "Clear errors" mark: failures from
// before t no longer count (see RequestRecord.Failed). Zero removes the mark.
// Nothing is deleted, so setting an earlier mark (or zero) brings them back.
func (s *Store) SetErrorsClearedAt(t time.Time) {
	if t.IsZero() {
		s.errorsClearedAt.Store(0)
		return
	}
	s.errorsClearedAt.Store(t.UnixNano())
}

// ErrorsClearedAt is the current mark (zero when none).
func (s *Store) ErrorsClearedAt() time.Time {
	if s == nil {
		return time.Time{}
	}
	n := s.errorsClearedAt.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

// MarkCleared sets ErrorCleared on the failures in recs that happened before
// the mark. History does it itself; callers that read the request list
// directly (Log.Recent) call it on their copy.
func (s *Store) MarkCleared(recs []RequestRecord) {
	mark := s.ErrorsClearedAt()
	if mark.IsZero() {
		return
	}
	for i := range recs {
		r := &recs[i]
		if (r.Status < 200 || r.Status >= 400) && r.Time.Before(mark) {
			r.ErrorCleared = true
		}
	}
}
