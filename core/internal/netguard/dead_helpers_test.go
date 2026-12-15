// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package netguard

// AllowLoopbackAnd allows localhost, 127.0.0.0/8, ::1 and the extra entries
// (exact hostnames or IP literals, case-insensitive).
func AllowLoopbackAnd(extra []string) func(string) bool {
	return func(host string) bool { return allowedStatic(host, extra) }
}
