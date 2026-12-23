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
// Older files with a plaintext "password" field are migrated on load; the old
// file stays as AdminCredentialsBackup until the password is changed. There
// are NO compiled-in default credentials: on first start a random password
// is generated, only its hash is stored, and the one-time plaintext goes to
// AdminInitialPasswordFile until the password is changed.
const (
	AdminCredentialsFile     = "admin-credentials.json"
	AdminCredentialsBackup   = AdminCredentialsFile + ".bak"
	AdminInitialPasswordFile = "admin-initial-password.txt"
	ConfigPasswordFile       = "config-password"
)

// rollbackPasswordPrefix marks a "password" that is no login here. GoProxy up
// to 1.0.0-dev+7113dfb does not know the hash and refuses to start when
// "password" is empty, so a rollback to it would end in a restart loop. A
// random value keeps it starting without storing the real password; after a
// rollback that value is the login.
const rollbackPasswordPrefix = "rollback-only-"

// adminCredentialsFile is the shape of AdminCredentialsFile. Password holds a
// real password only in legacy or hand-edited files; what is written is a
// rollbackPasswordPrefix value.
type adminCredentialsFile struct {
	Username     string `json:"username"`
	PasswordHash []byte `json:"passwordHash,omitempty"`
	Salt         []byte `json:"salt,omitempty"`
	MustChange   bool   `json:"mustChange,omitempty"`
	Password     string `json:"password,omitempty"`
}

// writeCredentials stores c in path with a fresh rollback value as password.
func writeCredentials(path string, c adminCredentialsFile) error {
	pw, err := randomPassword(firstRunPasswordLen)
	if err != nil {
		return err
	}
	c.Password = rollbackPasswordPrefix + pw
	payload, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WriteFile(path, payload, 0o600)
}

// WriteAdminCredentials persists the given username/password hash to
// <dataDir>/admin-credentials.json (0600) and removes the files that hold an
// earlier password in plaintext (the one-time initial password and the
// pre-migration backup). Used by handleChangePassword and the container first
// start.
func WriteAdminCredentials(dataDir, username, password string) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	hash, salt, err := HashPassword(password)
	if err != nil {
		return err
	}
	if err := writeCredentials(filepath.Join(dataDir, AdminCredentialsFile), adminCredentialsFile{Username: username, PasswordHash: hash, Salt: salt}); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(dataDir, AdminInitialPasswordFile))
	_ = os.Remove(filepath.Join(dataDir, AdminCredentialsBackup))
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
// <dataDir>/admin-credentials.json. The file stores only the Argon2id
// hash + salt (username, passwordHash, salt, mustChange) and a value for older
// versions (see rollbackPasswordPrefix); a legacy plaintext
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
		isRollback := len(creds.PasswordHash) > 0 && strings.HasPrefix(creds.Password, rollbackPasswordPrefix)
		if creds.Password != "" && !isRollback { // legacy or hand-edited file: migrate it
			pw := creds.Password
			hash, salt, herr := HashPassword(pw)
			if herr != nil {
				return herr
			}
			creds.PasswordHash, creds.Salt = hash, salt
			creds.MustChange = creds.MustChange || pw == defaultAdminPassword
			if berr := atomicfile.WriteFile(filepath.Join(dataDir, AdminCredentialsBackup), data, 0o600); berr != nil {
				return fmt.Errorf("back up admin credentials file: %w", berr)
			}
			if werr := writeCredentials(path, creds); werr != nil {
				return fmt.Errorf("migrate admin credentials file: %w", werr)
			}
			log.Printf("admin credentials migrated: %s now holds only a hash of the password. The old file is kept as %s until the password is changed. "+
				"An older GoProxy still starts on the new file; its login is then the \"password\" value in it (or copy the .bak back first to keep the old login)", path, AdminCredentialsBackup)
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
		if werr := writeCredentials(path, creds); werr != nil {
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
