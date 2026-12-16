package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/goproxy/goproxy-core/internal/config"
)

// minContainerPasswordLen is the shortest admin password accepted from
// GOPROXY_ADMIN_PASSWORD (or its _FILE form) on a first container start.
const minContainerPasswordLen = 8

// containerMode reports whether the daemon runs in the GoProxy image.
func containerMode() bool {
	return strings.TrimSpace(os.Getenv("GOPROXY_CONTAINER")) == "1"
}

// seedContainerAdmin creates <dataDir>/admin-credentials.json from
// GOPROXY_ADMIN_PASSWORD (or GOPROXY_ADMIN_PASSWORD_FILE) on the first start.
// An existing credentials file always wins over the environment, and the
// password value is never printed.
func seedContainerAdmin(dataDir string) error {
	path := filepath.Join(dataDir, config.AdminCredentialsFile)
	if _, err := os.Stat(path); err == nil {
		if os.Getenv("GOPROXY_ADMIN_PASSWORD") != "" || os.Getenv("GOPROXY_ADMIN_PASSWORD_FILE") != "" {
			log.Printf("GOPROXY_ADMIN_PASSWORD ignored: %s already exists; change the password in the web UI", config.AdminCredentialsFile)
		}
		return nil
	}
	pw, _, err := resolveSecret("admin-password", "", os.Getenv("GOPROXY_ADMIN_PASSWORD_FILE"), "GOPROXY_ADMIN_PASSWORD")
	if err != nil {
		return fmt.Errorf("admin password: %w", err)
	}
	if pw == "" {
		return fmt.Errorf("first start needs an admin password: set GOPROXY_ADMIN_PASSWORD in docker/.env (at least %d characters) and start again", minContainerPasswordLen)
	}
	if len(pw) < minContainerPasswordLen {
		return fmt.Errorf("GOPROXY_ADMIN_PASSWORD is too short: use at least %d characters in docker/.env and start again", minContainerPasswordLen)
	}
	if err := config.WriteAdminCredentials(dataDir, "admin", pw); err != nil {
		return fmt.Errorf("write admin credentials: %w", err)
	}
	return nil
}
