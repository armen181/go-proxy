package config

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/goproxy/goproxy-core/internal/atomicfile"
)

// AdminCredentialsFile is the per-machine file (in the data directory) that
// holds the web UI login username and Argon2id password hash/salt (0600).
// Older files with a plaintext "password" field are migrated on load. There
// are NO compiled-in default credentials: on first start a random password
// is generated, only its hash is stored, and the one-time plaintext goes to
// AdminInitialPasswordFile until the password is changed.
const (
	AdminCredentialsFile     = "admin-credentials.json"
	AdminInitialPasswordFile = "admin-initial-password.txt"
	ConfigPasswordFile       = "config-password"
)

// adminCredentialsFile is the shape of AdminCredentialsFile. Password is only
// read from legacy plaintext files and is never written.
type adminCredentialsFile struct {
	Username     string `json:"username"`
	PasswordHash []byte `json:"passwordHash,omitempty"`
	Salt         []byte `json:"salt,omitempty"`
	MustChange   bool   `json:"mustChange,omitempty"`
	Password     string `json:"password,omitempty"`
}

// WriteAdminCredentials persists the given username/password hash to
// <dataDir>/admin-credentials.json (0600) and removes the one-time initial
// password file. Used by handleChangePassword and the container first start.
func WriteAdminCredentials(dataDir, username, password string) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	hash, salt, err := HashPassword(password)
	if err != nil {
		return err
	}
	payload, err := json.MarshalIndent(adminCredentialsFile{Username: username, PasswordHash: hash, Salt: salt}, "", "  ")
	if err != nil {
		return err
	}
	if err := atomicfile.WriteFile(filepath.Join(dataDir, AdminCredentialsFile), payload, 0o600); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(dataDir, AdminInitialPasswordFile))
	return nil
}

// WriteConfigPassword writes the config encryption password to
// <dataDir>/config-password (0600) and returns its path. goproxy.sh passes
// this file to the daemon with --password-file.
func WriteConfigPassword(dataDir, password string) (string, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dataDir, ConfigPasswordFile)
	if err := atomicfile.WriteFile(path, []byte(password+"\n"), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// RandomPassword returns an n-character random password (for one-click
// encryption and first-run admin credentials).
func RandomPassword(n int) (string, error) { return randomPassword(n) }

// EnsureAdminAuth guarantees the config has a web UI login, sourced from
// <dataDir>/admin-credentials.json. The file now stores only the Argon2id
// hash + salt (username, passwordHash, salt, mustChange); a legacy plaintext
// file is migrated in place with the old bytes kept as .bak. On first start a
// random 24-character password is generated and written once to
// <dataDir>/admin-initial-password.txt (0600); the credential file itself
// never contains plaintext. MustChange is true for a generated password and
// for one still equal to the old default "admin".
func (c *Config) EnsureAdminAuth(dataDir string) error {
	path := filepath.Join(dataDir, AdminCredentialsFile)
	var creds adminCredentialsFile
	created := false
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if jerr := json.Unmarshal(data, &creds); jerr != nil {
			return fmt.Errorf("admin credentials file %s: invalid JSON (%w) — fix or delete the file", path, jerr)
		}
		if creds.Password != "" { // legacy plaintext file: migrate it
			pw := creds.Password
			creds.Password = ""
			hash, salt, herr := HashPassword(pw)
			if herr != nil {
				return herr
			}
			creds.PasswordHash, creds.Salt = hash, salt
			creds.MustChange = creds.MustChange || pw == defaultAdminPassword
			if berr := atomicfile.WriteFile(path+".bak", data, 0o600); berr != nil {
				return fmt.Errorf("back up admin credentials file: %w", berr)
			}
			payload, merr := json.MarshalIndent(creds, "", "  ")
			if merr != nil {
				return merr
			}
			if werr := atomicfile.WriteFile(path, payload, 0o600); werr != nil {
				return fmt.Errorf("migrate admin credentials file: %w", werr)
			}
			log.Printf("admin credentials migrated to hash-only (old file kept as %s.bak)", path)
		}
	case errors.Is(err, os.ErrNotExist):
		pw, perr := randomPassword(firstRunPasswordLen)
		if perr != nil {
			return perr
		}
		hash, salt, herr := HashPassword(pw)
		if herr != nil {
			return herr
		}
		creds = adminCredentialsFile{Username: "admin", PasswordHash: hash, Salt: salt, MustChange: true}
		payload, merr := json.MarshalIndent(creds, "", "  ")
		if merr != nil {
			return merr
		}
		if werr := atomicfile.WriteFile(path, payload, 0o600); werr != nil {
			return fmt.Errorf("write admin credentials file: %w", werr)
		}
		if werr := atomicfile.WriteFile(filepath.Join(dataDir, AdminInitialPasswordFile), []byte(pw+"\n"), 0o600); werr != nil {
			return fmt.Errorf("write initial admin password file: %w", werr)
		}
		created = true
		log.Printf("admin credentials written to %s (the initial password is in %s; it will be removed after the first password change)", path, filepath.Join(dataDir, AdminInitialPasswordFile))
	default:
		return fmt.Errorf("admin credentials file: %w", err)
	}

	if strings.TrimSpace(creds.Username) == "" || len(creds.PasswordHash) == 0 || len(creds.Salt) == 0 {
		return fmt.Errorf("admin credentials file %s must contain a username and password hash (delete it to reset)", path)
	}
	if len(creds.PasswordHash) != argonKeyLen || len(creds.Salt) != passwordSaltLen {
		return fmt.Errorf("admin credentials file %s has an invalid password hash", path)
	}
	c.AdminAuth = &AdminAuth{
		Username:     strings.TrimSpace(creds.Username),
		PasswordHash: creds.PasswordHash,
		Salt:         creds.Salt,
		MustChange:   created || creds.MustChange,
	}
	return nil
}

// firstRunPasswordLen is the length of the generated first-run password.
const firstRunPasswordLen = 24

// defaultAdminPassword is the old compiled-in password. A file still holding
// it is forced into a change on login.
const defaultAdminPassword = "admin"

// passwordAlphabet is the character set of generated passwords.
const passwordAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// randomPassword returns n characters drawn uniformly from passwordAlphabet
// using crypto/rand (rejection sampling avoids modulo bias).
func randomPassword(n int) (string, error) {
	const limit = 256 - (256 % len(passwordAlphabet)) // 248
	out := make([]byte, 0, n)
	buf := make([]byte, 64)
	for len(out) < n {
		if _, err := rand.Read(buf); err != nil {
			return "", err
		}
		for _, b := range buf {
			if int(b) >= limit {
				continue
			}
			out = append(out, passwordAlphabet[int(b)%len(passwordAlphabet)])
			if len(out) == n {
				break
			}
		}
	}
	return string(out), nil
}
