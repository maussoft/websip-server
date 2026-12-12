package state

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// accountsMagic is the marker websip-accounts put on its own state file, which
// is otherwise sealed the way ours is.
var accountsMagic = []byte("WSACCTSTA1")

// ReadAccountsServer decrypts the state.json that a websip-accounts server left
// in dir, and returns what is inside. It writes nothing, not even a key when
// there is none, so that whatever goes wrong can be tried again.
func ReadAccountsServer(dir string) ([]byte, error) {
	keyPath := filepath.Join(dir, "state.key")
	text, err := os.ReadFile(keyPath)
	if errors.Is(err, os.ErrNotExist) && os.Getenv(KeyEnv) != "" {
		text, err = []byte(os.Getenv(KeyEnv)), nil
	}
	if err != nil {
		return nil, err
	}
	key, err := decodeKey(strings.TrimSpace(string(text)))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", keyPath, err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	path := filepath.Join(dir, "state.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	body, ok := bytes.CutPrefix(b, accountsMagic)
	if !ok || len(body) < nonceSize {
		return nil, fmt.Errorf("%s is not the state of a websip-accounts server", path)
	}
	plain, err := aead.Open(nil, body[:nonceSize], body[nonceSize:], accountsMagic)
	if err != nil {
		return nil, fmt.Errorf("%s will not decrypt: the key is not the one it was written with, or it was edited", path)
	}
	return plain, nil
}
