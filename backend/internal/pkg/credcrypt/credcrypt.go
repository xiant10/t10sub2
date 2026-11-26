// Package credcrypt encrypts single secret values for storage.
//
// Encryption is deterministic: the same value of the same field gives the same
// text. SQL that compares secrets (compare-and-swap updates, accounts that share an
// API key) keeps working on the encrypted form. The cost is that equal secrets are
// visible as equal.
package credcrypt

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// Prefix starts every sealed value: Prefix + key id + ":" + base64.
const Prefix = "enc:v1:"

const (
	keySize   = 32
	nonceSize = 12
)

// ErrWrongKey means a value was sealed with another key, or was altered.
var ErrWrongKey = errors.New("credcrypt: value cannot be opened with the configured key")

// Sealer seals and opens values with one key.
type Sealer struct {
	aead  cipher.AEAD
	nonce []byte // key for deriving nonces
	id    string
}

// New returns a Sealer for a key of 64 hex characters.
func New(hexKey string) (*Sealer, error) {
	master, err := hex.DecodeString(strings.TrimSpace(hexKey))
	if err != nil || len(master) != keySize {
		return nil, errors.New("credentials encryption key must be 64 hex characters (openssl rand -hex 32)")
	}
	derive := func(info string) ([]byte, error) { return hkdf.Key(sha256.New, master, nil, info, keySize) }
	enc, err := derive("sub2api credentials encryption v1")
	if err != nil {
		return nil, err
	}
	nonce, err := derive("sub2api credentials nonce v1")
	if err != nil {
		return nil, err
	}
	id, err := derive("sub2api credentials key id v1")
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(enc)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: aead, nonce: nonce, id: hex.EncodeToString(id[:4])}, nil
}

// KeyID identifies the key without revealing it.
func (s *Sealer) KeyID() string { return s.id }

// Seal encrypts value. The field name is bound to it, so that a sealed value cannot
// be moved to another field.
func (s *Sealer) Seal(field, value string) string {
	// The nonce depends on the value, so it repeats only for equal values.
	mac := hmac.New(sha256.New, s.nonce)
	fmt.Fprintf(mac, "%d:%s:", len(field), field)
	mac.Write([]byte(value))
	nonce := mac.Sum(nil)[:nonceSize]
	sealed := s.aead.Seal(nonce, nonce, []byte(value), []byte(field))
	return Prefix + s.id + ":" + base64.RawStdEncoding.EncodeToString(sealed)
}

// Open decrypts a sealed value. Values without the prefix are returned unchanged.
func (s *Sealer) Open(field, value string) (string, error) {
	rest, ok := strings.CutPrefix(value, Prefix)
	if !ok {
		return value, nil
	}
	id, encoded, ok := strings.Cut(rest, ":")
	if !ok || id != s.id {
		return "", ErrWrongKey
	}
	raw, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil || len(raw) < nonceSize {
		return "", ErrWrongKey
	}
	plain, err := s.aead.Open(nil, raw[:nonceSize], raw[nonceSize:], []byte(field))
	if err != nil {
		return "", ErrWrongKey
	}
	return string(plain), nil
}
