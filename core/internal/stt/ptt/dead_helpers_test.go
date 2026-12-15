// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package ptt

import "github.com/goproxy/goproxy-core/internal/stt/settings"

// Update swaps the settings used by the next session.
func (c *Controller) Update(cfg settings.Settings) {
	c.mu.Lock()
	c.cfg = cfg
	c.mu.Unlock()
}
