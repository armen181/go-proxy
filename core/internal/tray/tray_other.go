//go:build !linux

package tray

// Controller is a no-op off Linux: the tray companion (goproxy-tray) is
// Linux-only, so the daemon runs without a tray on other platforms.
type Controller struct{}

// New returns a no-op Controller.
func New(adminPort int) *Controller { return &Controller{} }

// Start does nothing off Linux.
func (c *Controller) Start(enabled bool) {}

// SetEnabled does nothing off Linux.
func (c *Controller) SetEnabled(v bool) {}

// Stop does nothing off Linux.
func (c *Controller) Stop() {}
