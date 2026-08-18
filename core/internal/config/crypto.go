package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"

	"golang.org/x/crypto/argon2"
)

// argon2id parameters. These are the reference parameters recommended by the
// Argon2 RFC draft for interactive use; the password is a locally-chosen
// passphrase and the derived key guards the account keys at rest.
const (
	argonTime    = 1
	argonMemory  = 64 * 1024 // 64 MiB
	argonThreads = 4
	argonKeyLen  = 32 // AES-256
	nonceSize    = 12 // AES-GCM standard nonce
	// passwordSaltLen is the random salt length used for web UI password
	// hashes.
	passwordSaltLen = 16
)

// HashPassword derives an Argon2id hash + salt for a plaintext password. The
// 16-byte random salt is returned alongside the 32-byte derived key; callers
// store both (the plaintext password is never persisted).
func HashPassword(password string) (hash, salt []byte, err error) {
	salt = make([]byte, passwordSaltLen)
	if _, err = rand.Read(salt); err != nil {
		return nil, nil, err
	}
	hash = argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return hash, salt, nil
}

// VerifyPassword reports whether password matches the stored hash+salt. The
// derived key is compared in constant time against the stored hash.
func VerifyPassword(password string, hash, salt []byte) bool {
	if len(salt) != passwordSaltLen || len(hash) != argonKeyLen {
		return false
	}
	derived := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return subtle.ConstantTimeCompare(derived, hash) == 1
}

// encryptedEnvelope is the on-disk format for password-protected configs.
// Salt + nonce are stored alongside the ciphertext; the password itself is
// never persisted.
type encryptedEnvelope struct {
	KDF     string `json:"kdf"`
	Version int    `json:"version"`
	Salt    []byte `json:"salt"`
	Nonce   []byte `json:"nonce"`
	Data    []byte `json:"data"`
}

// Marshal serializes v to JSON. With a non-empty password the JSON payload is
// encrypted (AES-256-GCM, Argon2id-derived key) and wrapped in an envelope;
// with an empty password it is returned as plain JSON (headless/dev mode).
func Marshal(v any, password string) ([]byte, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if password == "" {
		return plain, nil
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	sealed := gcm.Seal(nil, nonce, plain, nil)
	return json.Marshal(encryptedEnvelope{
		KDF:     "argon2id",
		Version: 1,
		Salt:    salt,
		Nonce:   nonce,
		Data:    sealed,
	})
}

// Unmarshal parses data into v. It auto-detects the encrypted envelope
// (presence of a "kdf":"argon2id" marker). Wrong passwords and any
// modification of the ciphertext are detected by the GCM authentication tag
// and returned as errors.
func Unmarshal(data []byte, password string, v any) error {
	var env encryptedEnvelope
	if err := json.Unmarshal(data, &env); err == nil && env.KDF == "argon2id" {
		if password == "" {
			return errors.New("config file is encrypted but no password was provided")
		}
		key := argon2.IDKey([]byte(password), env.Salt, argonTime, argonMemory, argonThreads, argonKeyLen)
		block, err := aes.NewCipher(key)
		if err != nil {
			return err
		}
		gcm, err := cipher.NewGCM(block)
		if err != nil {
			return err
		}
		if len(env.Nonce) != nonceSize {
			return errors.New("config envelope has invalid nonce length")
		}
		plain, err := gcm.Open(nil, env.Nonce, env.Data, nil)
		if err != nil {
			return fmt.Errorf("config decrypt failed (wrong password or tampered file): %w", err)
		}
		return json.Unmarshal(plain, v)
	}
	// Plain JSON fallback.
	if password != "" {
		return errors.New("config file is not encrypted but a password was provided")
	}
	return json.Unmarshal(data, v)
}

// base64 helpers used by tests for tampering.
func b64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }
