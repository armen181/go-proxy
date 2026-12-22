package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// errRestart is how run says that it ended in order to be started again.
var errRestart = errors.New("restart")

// restartSelf replaces this process with a new goproxyd: the same process id,
// command line and environment, so that systemd, Docker and goproxy.sh do not
// notice. It starts the file this one was started from, which may be a newer
// version by now. Call it after the normal stop; it returns only when it
// failed.
func restartSelf() error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("restart: %w", err)
	}
	return fmt.Errorf("restart %s: %w", exe, syscall.Exec(exe, os.Args, os.Environ()))
}

// keepStdinToken puts an admin token that came through stdin into the
// environment, where the next start looks for it: stdin gives it only once.
func keepStdinToken(token string) error {
	if token == "" {
		return nil
	}
	return os.Setenv("GOPROXY_ADMIN_TOKEN", token)
}
