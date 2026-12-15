// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package google

// DroppedBytes reports FLAC bytes dropped due to upload backpressure.
func (s *Stream) DroppedBytes() int {
	s.qmu.Lock()
	defer s.qmu.Unlock()
	return s.dropped
}
