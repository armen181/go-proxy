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
)

// AdminCredentialsFile is the per-machine file (in the data directory) that
// holds the web UI login credentials in plaintext (0600). The config itself
// only ever stores the Argon2id hash. There are NO compiled-in default
// credentials: on first start a random password is generated and written
// here; editing the file and restarting changes the login.
const AdminCredentialsFile = "admin-credentials.json"

// adminCredentialsFile is the shape of AdminCredentialsFile.
type adminCredentialsFile struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// WriteAdminCredentials persists the given username/password to
// <dataDir>/admin-credentials.json (0600). Used by handleChangePassword.
func WriteAdminCredentials(dataDir, username, password string) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	payload, err := json.MarshalIndent(adminCredentialsFile{Username: username, Password: password}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dataDir, AdminCredentialsFile), payload, 0o600)
}

// EnsureAdminAuth guarantees the config has a web UI login, sourced from
// <dataDir>/admin-credentials.json ({"username": "...", "password": "..."},
// mode 0600). The file is the single source of truth: it is re-hashed into
// AdminAuth on every start, so editing the file + restart changes the login.
// When the file does not exist, a random 24-character password is generated
// and written to it (the plaintext exists only there; the config stores the
// hash). MustChange is set for a freshly generated password and for a file
// whose password is still the default "admin"; a user-chosen password leaves
// it unset.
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
	case errors.Is(err, os.ErrNotExist):
		pw, perr := randomPassword(firstRunPasswordLen)
		if perr != nil {
			return perr
		}
		creds = adminCredentialsFile{Username: "admin", Password: pw}
		payload, err := json.MarshalIndent(creds, "", "  ")
		if err != nil {
			return err
		}
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			return fmt.Errorf("write admin credentials file: %w", err)
		}
		created = true
		log.Printf("admin credentials written to %s", path)
	default:
		return fmt.Errorf("admin credentials file: %w", err)
	}

	if strings.TrimSpace(creds.Username) == "" || creds.Password == "" {
		return fmt.Errorf("admin credentials file %s must contain non-empty username and password", path)
	}
	hash, salt, err := HashPassword(creds.Password)
	if err != nil {
		return err
	}
	c.AdminAuth = &AdminAuth{
		Username:     strings.TrimSpace(creds.Username),
		PasswordHash: hash,
		Salt:         salt,
		MustChange:   created || creds.Password == defaultAdminPassword,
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
