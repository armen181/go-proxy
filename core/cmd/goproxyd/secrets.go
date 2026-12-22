package main

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Secret sources, in precedence order (see resolveSecret).
const (
	secretFromCredential = "credential"
	secretFromFile       = "file"
	secretFromEnv        = "env"
	secretFromFlag       = "flag"
)

// warnedFlagSecrets remembers which secret names already logged the argv
// warning, so it is emitted once per process.
var (
	warnedFlagSecretsMu sync.Mutex
	warnedFlagSecrets   = map[string]bool{}
)

// resolveSecret returns a secret from the most protected source available:
//
//  1. $CREDENTIALS_DIRECTORY/<name> (systemd LoadCredential=)
//  2. filePath (must not be readable by group or other)
//  3. the envName environment variable
//  4. flagValue (deprecated: visible to every local user through
//     /proc/<pid>/cmdline; logs a one-time warning)
//
// source reports which of credential|file|env|flag was used, or "" when none
// is set. A file that exists but is empty counts as unset. The returned value
// is whitespace-trimmed.
func resolveSecret(name, flagValue, filePath, envName string) (string, string, error) {
	if dir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY")); dir != "" {
		if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
			if v := strings.TrimSpace(string(b)); v != "" {
				return v, secretFromCredential, nil
			}
		}
	}
	if filePath != "" {
		fi, err := os.Stat(filePath)
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", name, err)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			return "", "", fmt.Errorf("%s file %s has unsafe permissions %o; make it owner-only (chmod 600)", name, filePath, fi.Mode().Perm())
		}
		b, err := os.ReadFile(filePath)
		if err != nil {
			return "", "", fmt.Errorf("%s: %w", name, err)
		}
		if v := strings.TrimSpace(string(b)); v != "" {
			return v, secretFromFile, nil
		}
	}
	if envName != "" {
		if v := strings.TrimSpace(os.Getenv(envName)); v != "" {
			return v, secretFromEnv, nil
		}
	}
	if v := strings.TrimSpace(flagValue); v != "" {
		warnedFlagSecretsMu.Lock()
		first := !warnedFlagSecrets[name]
		warnedFlagSecrets[name] = true
		warnedFlagSecretsMu.Unlock()
		if first {
			log.Printf("warning: %s passed on the command line is visible to all local users; use a -file flag, the environment, or systemd LoadCredential instead", name)
		}
		return v, secretFromFlag, nil
	}
	return "", "", nil
}

// resolveConfigPassword returns the config password: from the usual sources,
// else from <dataDir>/config-password. "Encrypt config" writes that file, and
// Docker, a systemd unit or a plain command line do not pass it on.
func resolveConfigPassword(dataDir, flagValue, filePath string) (string, error) {
	pw, _, err := resolveSecret("config-password", flagValue, filePath, "GOPROXY_PASSWORD")
	if err != nil || pw != "" {
		return pw, err
	}
	file := filepath.Join(dataDir, config.ConfigPasswordFile)
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	pw, _, err = resolveSecret("config-password", "", file, "")
	return pw, err
}
