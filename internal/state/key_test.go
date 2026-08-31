package state

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

// The first run makes a key and keeps it, because a key that changed would
// take every account with it.
func TestTheKeyIsMadeOnceAndThenKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.key")

	first, created, err := LoadKey(path)
	if err != nil || !created {
		t.Fatalf("first run: %v, created %v", err, created)
	}
	if len(first) != KeySize {
		t.Fatalf("the key is %d bytes", len(first))
	}
	second, created, err := LoadKey(path)
	if err != nil || created {
		t.Fatalf("second run: %v, created %v", err, created)
	}
	if string(first) != string(second) {
		t.Error("the key changed between runs, which would lose every account")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("the key file is mode %o", perm)
	}
}

// A key handed over by the environment is not written down, which is the one
// arrangement that makes this worth more than keeping the state file from
// being read out of a backup.
func TestTheEnvironmentWinsAndLeavesNoKeyBehind(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.key")
	want := testKey(7)
	t.Setenv(KeyEnv, base64.StdEncoding.EncodeToString(want))

	got, created, err := LoadKey(path)
	if err != nil || created {
		t.Fatalf("with the environment set: %v, created %v", err, created)
	}
	if string(got) != string(want) {
		t.Error("it did not use the key it was given")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("it wrote the key down anyway")
	}
}

// A key that is not a key is refused rather than padded, truncated or hashed
// into one, because each of those silently makes a different key.
func TestAKeyThatIsNotOneIsRefused(t *testing.T) {
	for name, text := range map[string]string{
		"not base64": "this is not base64 !!",
		"too short":  base64.StdEncoding.EncodeToString([]byte("short")),
		"too long":   base64.StdEncoding.EncodeToString(make([]byte, KeySize+1)),
		"empty-ish":  "====",
	} {
		t.Setenv(KeyEnv, text)
		if _, _, err := LoadKey(filepath.Join(t.TempDir(), "state.key")); err == nil {
			t.Errorf("%s was accepted as a key", name)
		}
	}
}

// And the same for one that is in the file rather than the environment.
func TestAKeyFileThatIsNotOneIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.key")
	if err := os.WriteFile(path, []byte("nonsense"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadKey(path); err == nil {
		t.Error("a key file full of nonsense was accepted")
	}
}
