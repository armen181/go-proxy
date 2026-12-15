//go:build linux

package tray

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Controller optionally spawns a tray child process (core/cmd/goproxy-tray).
// When TrayEnabled is false the controller is inert — zero goroutines, zero
// extra RAM beyond the ~16 MB daemon. When enabled, a small CGo child (~10 MB)
// hosts the GTK tray; click opens the web dashboard at
// http://127.0.0.1:<adminPort>/. Disabling kills the child and frees its RSS.
// The daemon itself never links libgtk / libappindicator.

type Controller struct {
	mu        sync.Mutex
	adminPort int
	enabled   bool
	cmd       *exec.Cmd
	waitCh    chan struct{}
	selfExe   string
}

func New(adminPort int) *Controller {
	exe, _ := os.Executable()
	return &Controller{adminPort: adminPort, selfExe: exe}
}

func (c *Controller) Start(enabled bool) {
	c.mu.Lock()
	c.enabled = enabled
	c.mu.Unlock()
	if enabled {
		c.spawn()
	}
}

func (c *Controller) SetEnabled(v bool) {
	c.mu.Lock()
	was := c.enabled
	c.enabled = v
	c.mu.Unlock()
	if v && !was {
		c.spawn()
	} else if !v && was {
		c.kill()
	}
}

func (c *Controller) Stop() { c.kill() }

func (c *Controller) spawn() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cmd != nil && c.cmd.Process != nil {
		return
	}
	trayBin := c.trayBin()
	if _, err := os.Stat(trayBin); err != nil {
		return
	}
	cmd := exec.Command(trayBin, fmt.Sprintf("--admin-port=%d", c.adminPort))
	cmd.Env = append(os.Environ(), "GDK_BACKEND=x11")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// The daemon is often started from a background shell where SIGINT is
	// ignored, and children inherit that disposition; SIGTERM plus a
	// parent-death signal guarantees the tray never outlives the daemon.
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
	if err := cmd.Start(); err != nil {
		return
	}
	c.cmd = cmd
	waitCh := make(chan struct{})
	c.waitCh = waitCh
	go func(proc *os.Process) {
		_, _ = proc.Wait()
		close(waitCh)
		c.mu.Lock()
		if c.cmd != nil && c.cmd.Process != nil && c.cmd.Process.Pid == proc.Pid {
			c.cmd = nil
			c.waitCh = nil
		}
		c.mu.Unlock()
	}(cmd.Process)
}

func (c *Controller) kill() {
	c.mu.Lock()
	cmd := c.cmd
	waitCh := c.waitCh
	c.cmd = nil
	c.waitCh = nil
	c.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	if waitCh != nil {
		select {
		case <-waitCh:
			return
		case <-time.After(2 * time.Second):
		}
	}
	_ = cmd.Process.Kill()
	if waitCh != nil {
		select {
		case <-waitCh:
		case <-time.After(time.Second):
		}
	}
}

func (c *Controller) trayBin() string {
	if c.selfExe != "" {
		if exeTray := c.selfExe + "-tray"; fileExists(exeTray) {
			return exeTray
		}
		dirTray := c.selfExe + "-tray"
		if alt := dirTray; fileExists(alt) {
			return alt
		}
		candidates := []string{
			c.selfExe + "-tray",
			candidateBin(c.selfExe, "goproxyd-tray"),
			candidateBin(c.selfExe, "goproxy-tray"),
			"goproxyd-tray",
			"goproxy-tray",
		}
		for _, cand := range candidates {
			if fileExists(cand) {
				return cand
			}
		}
		return c.selfExe + "-tray"
	}
	return "goproxyd-tray"
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func candidateBin(selfExe, base string) string {
	for i := len(selfExe) - 1; i >= 0; i-- {
		if selfExe[i] == '/' {
			return selfExe[:i+1] + base
		}
	}
	return base
}
