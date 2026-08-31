package state

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
)

// KeySize is 32 bytes, which makes it AES-256.
const KeySize = 32

// KeyEnv is where a key can be handed to the process instead of being kept in
// a file beside the state it protects.
//
// This is the one arrangement that makes the encryption worth more than
// obfuscation. A key in a file next to the thing it encrypts protects against
// the state file being copied somewhere the key was not: a backup, a snapshot,
// an rsync, a support bundle. It does not protect against anybody who can read
// the directory. A key that never touches the disk does, and systemd can hand
// one over from a TPM sealed credential:
//
//	LoadCredentialEncrypted=state.key:/etc/credstore.encrypted/state.key
//	Environment=STATE_KEY=...   # or read the credential in a wrapper
const KeyEnv = "STATE_KEY"

// LoadKey finds the key to encrypt the state with, generating one the first
// time. It reports whether it made a new one, because that is the moment any
// state written by an earlier key stops being readable.
//
// The environment wins over the file. A machine that can supply the key
// without writing it down should not have a copy of it lying beside the state.
func LoadKey(path string) (key []byte, created bool, err error) {
	if text := strings.TrimSpace(os.Getenv(KeyEnv)); text != "" {
		key, err := decodeKey(text)
		if err != nil {
			return nil, false, fmt.Errorf("state: %s: %w", KeyEnv, err)
		}
		return key, false, nil
	}

	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		key, err := decodeKey(strings.TrimSpace(string(b)))
		if err != nil {
			return nil, false, fmt.Errorf("state: %s: %w", path, err)
		}
		return key, false, nil
	case !os.IsNotExist(err):
		return nil, false, err
	}

	key = make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, false, err
	}
	text := base64.StdEncoding.EncodeToString(key) + "\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		return nil, false, err
	}
	return key, true, nil
}

func decodeKey(text string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return nil, errors.New("the key is not base64")
	}
	if len(key) != KeySize {
		return nil, fmt.Errorf("the key is %d bytes, want %d", len(key), KeySize)
	}
	return key, nil
}
