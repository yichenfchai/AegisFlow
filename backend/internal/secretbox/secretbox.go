// Package secretbox seals short secrets at rest with AES-256-GCM and a caller
// supplied additional-authenticated-data value.
//
// It is the one shared implementation behind the encrypted credentials of the
// deployment targets, the independent write-only secret store and the private
// repository credentials: the ciphertext layout is always
// [12-byte random nonce][ciphertext+tag], a fresh random nonce per write means
// two equal plaintexts never produce equal ciphertexts, and a key must be
// exactly 32 bytes (AES-256). The AAD binds each ciphertext to the row it was
// sealed for, so a blob copied to another row cannot be opened there.
//
// The package deliberately has no database or HTTP dependency: callers own the
// AAD naming and the error mapping.
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"io"
)

// KeySize is the required key length: AES-256.
const KeySize = 32

var (
	// ErrNotConfigured means no (or no valid) key was supplied: sealing and
	// opening are impossible, and the caller maps this to its own 503 state.
	ErrNotConfigured = errors.New("secret storage is not configured")
	// ErrMalformed means the sealed value is shorter than a nonce plus tag, so
	// it cannot be a value produced by Seal.
	ErrMalformed = errors.New("sealed secret is malformed")
	// ErrDecrypt is the single generic failure reported for an authentication
	// error. It deliberately says nothing about which key was tried, so it is
	// not a probing oracle.
	ErrDecrypt = errors.New("sealed secret cannot be decrypted")
)

// Box is an immutable AEAD configured with one key. The zero value is not
// configured; use New.
type Box struct {
	key []byte
}

// New copies the key so a caller cannot mutate it later. A key of any other
// length than 32 bytes leaves the box unconfigured instead of failing the
// process: an absent AEGIS_SECRET_KEY is a documented, valid state.
func New(key []byte) *Box {
	copied := append([]byte(nil), key...)
	if len(copied) != KeySize {
		copied = nil
	}
	return &Box{key: copied}
}

// Configured reports whether sealing and opening are available.
func (b *Box) Configured() bool { return b != nil && len(b.key) == KeySize }

// Seal encrypts plaintext for the given AAD. The output layout is
// [12-byte random nonce][ciphertext+tag].
func (b *Box) Seal(aad []byte, plaintext string) ([]byte, error) {
	if !b.Configured() {
		return nil, ErrNotConfigured
	}
	aead, err := b.aead()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, []byte(plaintext), aad), nil
}

// Open decrypts a value sealed by Seal for the same AAD.
func (b *Box) Open(aad, sealed []byte) (string, error) {
	if !b.Configured() {
		return "", ErrNotConfigured
	}
	aead, err := b.aead()
	if err != nil {
		return "", err
	}
	if len(sealed) < aead.NonceSize()+aead.Overhead() {
		return "", ErrMalformed
	}
	plain, err := aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], aad)
	if err != nil {
		return "", ErrDecrypt
	}
	return string(plain), nil
}

func (b *Box) aead() (cipher.AEAD, error) {
	block, err := aes.NewCipher(b.key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
