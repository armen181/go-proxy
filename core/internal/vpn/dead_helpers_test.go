// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package vpn

import "context"

// SetExecFn overrides docker command execution (for tests).
func (m *DockerManager) SetExecFn(fn func(ctx context.Context, args ...string) ([]byte, error)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.execFn = fn
}
