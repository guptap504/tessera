package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	argonTime    uint32 = 3
	argonMemory  uint32 = 64 * 1024
	argonThreads uint8  = 4
	argonKeyLen  uint32 = 32
)

// Vault manages AES-256-GCM secret encryption using an auto-generated 0600 master key
// and supports deriving cryptographically isolated per-user sub-vaults.
type Vault struct {
	rawKey [32]byte
	aead   cipher.AEAD
}

// LoadOrCreateVault loads a master key from envKey (if non-empty) or keyFilePath.
// If keyFilePath does not exist, a fresh 32-byte CSPRNG key is generated with 0600 permissions.
func LoadOrCreateVault(keyFilePath, envKey string) (*Vault, error) {
	var rawKey []byte
	if trimmed := strings.TrimSpace(envKey); trimmed != "" {
		if len(trimmed) < 32 {
			return nil, errors.New("TESSERA_MASTER_KEY must be at least 32 characters")
		}
		sum := sha256.Sum256([]byte(trimmed))
		rawKey = sum[:]
	} else {
		data, err := os.ReadFile(keyFilePath)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("read master key: %w", err)
			}
			if err := os.MkdirAll(filepath.Dir(keyFilePath), 0o700); err != nil {
				return nil, fmt.Errorf("create key directory: %w", err)
			}
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				return nil, fmt.Errorf("generate master key: %w", err)
			}
			encoded := hex.EncodeToString(buf)
			tmpPath := keyFilePath + ".tmp"
			if err := os.WriteFile(tmpPath, []byte(encoded+"\n"), 0o600); err != nil {
				return nil, fmt.Errorf("write master key: %w", err)
			}
			if err := os.Rename(tmpPath, keyFilePath); err != nil {
				return nil, fmt.Errorf("commit master key: %w", err)
			}
			rawKey = buf
		} else {
			decoded, err := hex.DecodeString(strings.TrimSpace(string(data)))
			if err != nil || len(decoded) != 32 {
				return nil, errors.New("corrupt master.key file (expected 64 hex characters)")
			}
			rawKey = decoded
		}
	}

	return newVaultFromRawKey(rawKey)
}

// NewVaultFromRawKey constructs an AES-256-GCM Vault directly from a 32-byte key.
func NewVaultFromRawKey(rawKey []byte) (*Vault, error) {
	return newVaultFromRawKey(rawKey)
}

func newVaultFromRawKey(rawKey []byte) (*Vault, error) {
	if len(rawKey) != 32 {
		return nil, errors.New("vault key must be exactly 32 bytes")
	}
	block, err := aes.NewCipher(rawKey)
	if err != nil {
		return nil, fmt.Errorf("init aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init aes-gcm: %w", err)
	}
	var v Vault
	copy(v.rawKey[:], rawKey)
	v.aead = aead
	return &v, nil
}

// DeriveUserVault derives a domain-separated 256-bit AES-GCM sub-vault scoped exclusively
// to a single user ID so ciphertexts from one user's SQLite DB cannot be decrypted by another's.
func (v *Vault) DeriveUserVault(userID string) (*Vault, error) {
	trimmed := strings.TrimSpace(userID)
	if trimmed == "" {
		return nil, errors.New("userID is required to derive user vault")
	}
	mac := hmac.New(sha256.New, v.rawKey[:])
	_, _ = mac.Write([]byte("tessera-user-vault-v1:"))
	_, _ = mac.Write([]byte(trimmed))
	derived := mac.Sum(nil)
	return newVaultFromRawKey(derived)
}

// Seal encrypts plaintext with AES-256-GCM and a fresh 96-bit random nonce.
func (v *Vault) Seal(plaintext string) (string, error) {
	nonce := make([]byte, v.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate nonce: %w", err)
	}
	sealed := v.aead.Seal(nil, nonce, []byte(plaintext), nil)
	return base64.RawURLEncoding.EncodeToString(nonce) + "." + base64.RawURLEncoding.EncodeToString(sealed), nil
}

// Open decrypts and authenticates a payload produced by Seal.
func (v *Vault) Open(payload string) (string, error) {
	parts := strings.Split(payload, ".")
	if len(parts) != 2 {
		return "", errors.New("invalid encrypted payload format")
	}
	nonce, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || len(nonce) != v.aead.NonceSize() {
		return "", errors.New("invalid encrypted nonce")
	}
	ciphertext, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("invalid ciphertext encoding")
	}
	plain, err := v.aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", errors.New("decrypt failed: authentication tag mismatch")
	}
	return string(plain), nil
}

// SealBytes encrypts binary data with AES-256-GCM, prepending a fresh 96-bit random nonce.
func (v *Vault) SealBytes(plain []byte) ([]byte, error) {
	nonceSize := v.aead.NonceSize()
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	out := make([]byte, nonceSize, nonceSize+len(plain)+v.aead.Overhead())
	copy(out, nonce)
	return v.aead.Seal(out, nonce, plain, nil), nil
}

// OpenBytes decrypts and authenticates a binary payload produced by SealBytes.
func (v *Vault) OpenBytes(sealed []byte) ([]byte, error) {
	nonceSize := v.aead.NonceSize()
	if len(sealed) < nonceSize+v.aead.Overhead() {
		return nil, errors.New("encrypted payload too short")
	}
	nonce := sealed[:nonceSize]
	ciphertext := sealed[nonceSize:]
	plain, err := v.aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, errors.New("decrypt binary payload failed: authentication tag mismatch")
	}
	return plain, nil
}

// HashPassword hashes a plaintext password with Argon2id.
func HashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf(
		"$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		argonMemory,
		argonTime,
		argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key),
	), nil
}

// VerifyPassword verifies a plaintext password against an Argon2id hash in constant time.
func VerifyPassword(encodedHash, password string) bool {
	parts := strings.Split(encodedHash, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var mem, timeCost uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &timeCost, &threads); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) == 0 {
		return false
	}
	computed := argon2.IDKey([]byte(password), salt, timeCost, mem, threads, uint32(len(expected)))
	return subtle.ConstantTimeCompare(computed, expected) == 1
}

// RandomToken returns a URL-safe CSPRNG token of byteLen random bytes.
func RandomToken(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// HashToken hashes an opaque token using SHA-256 hex encoding.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// PKCEChallenge computes the S256 OAuth2 PKCE code_challenge for a verifier.
func PKCEChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}
