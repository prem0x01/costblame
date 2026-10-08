// Package settings stores the configuration entered in the setup UI. Secret
// values (tokens, API keys, webhook secrets) are encrypted before they reach the
// database.
package settings

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// KeyEnv names the environment variable that supplies the encryption key
// (32 random bytes, base64). When unset, a key file is created next to the
// database instead.
const KeyEnv = "COSTBLAME_SECRET_KEY"

const keyLen = 32

// ErrUnreadable means a stored secret cannot be decrypted, normally because the
// key changed or was lost. The caller shows "enter this secret again".
var ErrUnreadable = errors.New("stored secret cannot be decrypted")

// Box encrypts and decrypts individual secret values with AES-256-GCM. The
// field's name is bound in as associated data, so a ciphertext cannot be moved
// from one field to another.
type Box struct{ aead cipher.AEAD }

// NewBox builds a Box from a 32-byte key.
func NewBox(key []byte) (*Box, error) {
	if len(key) != keyLen {
		return nil, fmt.Errorf("secret key must be %d bytes, got %d", keyLen, len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// Seal encrypts plaintext for the named field.
func (b *Box) Seal(field, plaintext string) (string, error) {
	nonce := make([]byte, b.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	out := b.aead.Seal(nonce, nonce, []byte(plaintext), []byte(field))
	return "v1:" + base64.RawStdEncoding.EncodeToString(out), nil
}

// Open decrypts a value produced by Seal for the same field.
func (b *Box) Open(field, sealed string) (string, error) {
	raw, ok := strings.CutPrefix(sealed, "v1:")
	if !ok {
		return "", ErrUnreadable
	}
	data, err := base64.RawStdEncoding.DecodeString(raw)
	if err != nil || len(data) < b.aead.NonceSize() {
		return "", ErrUnreadable
	}
	n := b.aead.NonceSize()
	plain, err := b.aead.Open(nil, data[:n], data[n:], []byte(field))
	if err != nil {
		return "", ErrUnreadable
	}
	return string(plain), nil
}

// LoadBox returns the encryption box: the key from COSTBLAME_SECRET_KEY if set,
// otherwise the key file at keyPath, created (mode 0600, never overwritten) on
// first use. An empty keyPath (in-memory database) uses a random key that lives
// only as long as the process.
func LoadBox(keyPath string) (*Box, error) {
	if env := strings.TrimSpace(os.Getenv(KeyEnv)); env != "" {
		key, err := decodeKey(env)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", KeyEnv, err)
		}
		return NewBox(key)
	}
	key := make([]byte, keyLen)
	if keyPath == "" {
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		return NewBox(key)
	}
	if data, err := os.ReadFile(keyPath); err == nil {
		key, err := decodeKey(strings.TrimSpace(string(data)))
		if err != nil {
			return nil, fmt.Errorf("key file %s: %w", keyPath, err)
		}
		return NewBox(key)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return nil, err
	}
	// O_EXCL: if two processes race, exactly one creates the key and the other reads it.
	f, err := os.OpenFile(keyPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return LoadBox(keyPath)
	}
	if err != nil {
		return nil, err
	}
	_, werr := f.WriteString(base64.StdEncoding.EncodeToString(key) + "\n")
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return nil, werr
	}
	return NewBox(key)
}

func decodeKey(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if key, err := enc.DecodeString(s); err == nil && len(key) == keyLen {
			return key, nil
		}
	}
	return nil, fmt.Errorf("must be %d random bytes, base64-encoded", keyLen)
}

// KeyPathFor returns where the key file lives for a SQLite DSN: next to the
// database file. It returns "" for in-memory databases.
func KeyPathFor(dsn string) string {
	path := strings.TrimPrefix(dsn, "file:")
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	if path == "" || path == ":memory:" || strings.Contains(path, "mode=memory") {
		return ""
	}
	return filepath.Join(filepath.Dir(path), "costblame.key")
}
