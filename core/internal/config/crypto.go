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
	defer clear(derived)
	return subtle.ConstantTimeCompare(derived, hash) == 1
}

// Envelope versions. v1 is the format written before this change (Argon2id
// t=1, no stored parameters, no AAD, field "version"/"data"); it is read-only.
// v2 stores its Argon2id parameters and binds them as GCM additional data.
const (
	envelopeVersionLegacy = 1
	envelopeVersion       = 2

	// envelopeTime is the Argon2id time cost used for new envelopes. The
	// password hashes above keep argonTime so existing admin-credentials
	// hashes still verify.
	envelopeTime = 3
	// minEnvelopeTime / minEnvelopeMemory bound the parameters a v2 envelope
	// may carry, so a tampered file cannot request a trivial KDF.
	minEnvelopeTime   = 1
	minEnvelopeMemory = 8192
	envelopeSaltLen   = 16
)

// KDF says how the key of a password-protected file is derived. It is stored
// in the file; the password never is.
type KDF struct {
	Name string `json:"kdf"`
	T    uint32 `json:"t"`
	M    uint32 `json:"m"`
	P    uint8  `json:"p"`
	Salt []byte `json:"salt"`
}

// KDFName is the one key derivation there is.
const KDFName = "argon2id"

// NewKDF returns the parameters for a new file, with a fresh salt: every file
// has a key of its own.
func NewKDF() (KDF, error) {
	k := KDF{Name: KDFName, T: envelopeTime, M: argonMemory, P: argonThreads, Salt: make([]byte, envelopeSaltLen)}
	_, err := rand.Read(k.Salt)
	return k, err
}

// Cipher derives the key from the password and returns its AES-256-GCM cipher.
func (k KDF) Cipher(password string) (cipher.AEAD, error) {
	key := argon2.IDKey([]byte(password), k.Salt, k.T, k.M, k.P, argonKeyLen)
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// envelopeV2 is the on-disk format for password-protected configs. Salt and
// nonce are stored alongside the ciphertext. The KDF parameters are
// authenticated as GCM additional data.
type envelopeV2 struct {
	V int `json:"v"`
	KDF
	Nonce []byte `json:"nonce"`
	CT    []byte `json:"ct"`
}

// envelopeRaw decodes both envelope versions and the plaintext probe.
type envelopeRaw struct {
	KDF     string `json:"kdf"`
	V       int    `json:"v"`
	Version int    `json:"version"`
	T       uint32 `json:"t"`
	M       uint32 `json:"m"`
	P       uint8  `json:"p"`
	Salt    []byte `json:"salt"`
	Nonce   []byte `json:"nonce"`
	CT      []byte `json:"ct"`
	Data    []byte `json:"data"`
}

// envelopeAAD is the canonical byte string bound to the ciphertext: v|kdf|t|m|p|salt.
func envelopeAAD(v int, kdf string, t, m uint32, p uint8, salt []byte) []byte {
	return []byte(fmt.Sprintf("%d|%s|%d|%d|%d|%s", v, kdf, t, m, p, b64(salt)))
}

// Marshal serializes v to JSON. With a non-empty password the JSON payload is
// encrypted (AES-256-GCM, Argon2id-derived key) and wrapped in a v2 envelope;
// with an empty password it is returned as plain JSON (headless/dev mode).
func Marshal(v any, password string) ([]byte, error) {
	plain, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if password == "" {
		return plain, nil
	}
	kdf, err := NewKDF()
	if err != nil {
		return nil, err
	}
	gcm, err := kdf.Cipher(password)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	aad := envelopeAAD(envelopeVersion, kdf.Name, kdf.T, kdf.M, kdf.P, kdf.Salt)
	return json.Marshal(envelopeV2{V: envelopeVersion, KDF: kdf, Nonce: nonce, CT: gcm.Seal(nil, nonce, plain, aad)})
}

// Errors of Unmarshal that say nothing against the file itself. Any other
// error means that the file is damaged.
var (
	errNoPassword   = errors.New("config file is encrypted but no password was provided: put it in the file config-password in the data folder (mode 0600) or in GOPROXY_PASSWORD")
	errNotEncrypted = errors.New("config file is not encrypted but a password was provided")
	errDecrypt      = errors.New("config decrypt failed (wrong password or tampered file)")
)

// Unmarshal parses data into v. It auto-detects the encrypted envelope
// (presence of a "kdf" marker) and reads both v1 (legacy) and v2.
// Wrong passwords and any modification of the envelope are detected by the
// GCM authentication tag and returned as errors. Only whole JSON without that
// marker counts as plaintext: a torn envelope is damaged, not "not encrypted".
func Unmarshal(data []byte, password string, v any) error {
	if !json.Valid(data) {
		return errors.New("the file is not complete JSON")
	}
	var probe struct {
		KDF json.RawMessage `json:"kdf"`
	}
	if err := json.Unmarshal(data, &probe); err == nil && probe.KDF != nil {
		var env envelopeRaw
		if err := json.Unmarshal(data, &env); err != nil {
			return fmt.Errorf("config envelope: %w", err)
		}
		if env.KDF != KDFName {
			return fmt.Errorf("config envelope uses an unknown key derivation %q", env.KDF)
		}
		if password == "" {
			return errNoPassword
		}
		return openEnvelope(env, password, v)
	}
	if password != "" {
		return errNotEncrypted
	}
	return json.Unmarshal(data, v)
}

// openEnvelope decrypts a v1 or v2 envelope into v.
func openEnvelope(env envelopeRaw, password string, v any) error {
	version := env.V
	if version == 0 {
		version = env.Version
	}
	if version == 0 {
		version = envelopeVersionLegacy
	}
	var (
		t, m uint32
		p    uint8
		ct   []byte
		aad  []byte
	)
	switch version {
	case envelopeVersionLegacy:
		// Pre-v2 files: fixed legacy cost, no stored parameters, no AAD.
		t, m, p = 1, argonMemory, argonThreads
		ct = env.Data
	case envelopeVersion:
		if env.T < minEnvelopeTime || env.M < minEnvelopeMemory || env.P < 1 {
			return errors.New("config envelope has invalid argon2id parameters")
		}
		t, m, p = env.T, env.M, env.P
		ct = env.CT
		aad = envelopeAAD(envelopeVersion, env.KDF, t, m, p, env.Salt)
	default:
		return fmt.Errorf("config envelope version %d is not supported", version)
	}
	if len(env.Salt) < envelopeSaltLen {
		return errors.New("config envelope salt is too short")
	}
	if len(env.Nonce) != nonceSize {
		return errors.New("config envelope has invalid nonce length")
	}
	gcm, err := KDF{T: t, M: m, P: p, Salt: env.Salt}.Cipher(password)
	if err != nil {
		return err
	}
	plain, err := gcm.Open(nil, env.Nonce, ct, aad)
	if err != nil {
		return fmt.Errorf("%w: %w", errDecrypt, err)
	}
	defer clear(plain)
	return json.Unmarshal(plain, v)
}

// base64 helpers used by tests for tampering.
func b64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }
