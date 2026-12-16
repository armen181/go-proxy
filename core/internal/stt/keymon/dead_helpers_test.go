//go:build linux

// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package keymon

// handleKey is the device-less entry point used by tests.
func (m *Monitor) handleKey(code uint16, value int32) { m.handleKeyFrom(nil, code, value) }
