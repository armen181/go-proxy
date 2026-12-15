// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package router

// Preferred returns the manual override account id ("" if none).
func (r *Router) Preferred() string { return r.cur.Load().preferred }

// Paused reports the kill-switch state.
