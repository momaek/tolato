package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/hkdf"
)

// SecretBox encrypts secrets for the database with AES-256-GCM. Its key is
// derived from security.encrypt_key in config.yaml, so it survives restarts and
// is the same on every instance sharing the config.
type SecretBox struct {
	current  cipher.AEAD
	previous []cipher.AEAD
}

const sealedPrefix = "v1:"

var errCannotOpen = errors.New("stored secret does not decrypt with security.encrypt_key")

// NewSecretBox builds a box that seals with encryptKey and also opens what
// was sealed under any of the previous keys.
func NewSecretBox(encryptKey string, previous ...string) (*SecretBox, error) {
	current, err := newAEAD(encryptKey)
	if err != nil {
		return nil, err
	}
	b := &SecretBox{current: current}
	for _, k := range previous {
		old, err := newAEAD(k)
		if err != nil {
			return nil, fmt.Errorf("previous key: %w", err)
		}
		b.previous = append(b.previous, old)
	}
	return b, nil
}

func newAEAD(encryptKey string) (cipher.AEAD, error) {
	if encryptKey == "" {
		return nil, errors.New("security.encrypt_key must not be empty")
	}
	// The info string ties the derived key to this use, so another feature can
	// derive its own from the same encrypt_key.
	key := make([]byte, 32)
	if _, err := io.ReadFull(hkdf.New(sha256.New, []byte(encryptKey), nil, []byte("tolato/totp-secret/v1")), key); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts plain. The result only opens with the same context, which stops
// one user's sealed secret from being copied into another's row.
func (b *SecretBox) Seal(plain []byte, context string) (string, error) {
	nonce := make([]byte, b.current.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return sealedPrefix + base64.RawStdEncoding.EncodeToString(b.current.Seal(nonce, nonce, plain, []byte(context))), nil
}

// Open decrypts a sealed value. stale means it was sealed under a previous key
// and should be sealed again.
func (b *SecretBox) Open(sealed, context string) (plain []byte, stale bool, err error) {
	enc, ok := strings.CutPrefix(sealed, sealedPrefix)
	if !ok {
		return nil, false, errCannotOpen
	}
	raw, err := base64.RawStdEncoding.DecodeString(enc)
	if err != nil {
		return nil, false, errCannotOpen
	}
	for i, aead := range append([]cipher.AEAD{b.current}, b.previous...) {
		if len(raw) < aead.NonceSize() {
			break
		}
		if plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], []byte(context)); err == nil {
			return plain, i > 0, nil
		}
	}
	return nil, false, errCannotOpen
}
