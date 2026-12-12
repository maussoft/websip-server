package state

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"
)

type doc struct {
	Version int      `json:"version"`
	Secrets []string `json:"secrets"`
}

func key(t *testing.T) []byte {
	t.Helper()
	k := make([]byte, KeySize)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestItComesBackTheWayItWentIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	f, err := Open(path, key(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := doc{Version: 1, Secrets: []string{"hunter2", "swordfish"}}
	if err := f.Save(want); err != nil {
		t.Fatal(err)
	}
	var got doc
	found, err := f.Load(&got)
	if err != nil || !found {
		t.Fatalf("load: found=%v err=%v", found, err)
	}
	if len(got.Secrets) != 2 || got.Secrets[0] != "hunter2" {
		t.Errorf("came back as %+v", got)
	}
}

func TestNothingWrittenYetIsNotAFailure(t *testing.T) {
	f, _ := Open(filepath.Join(t.TempDir(), "state.json"), key(t), nil)
	var got doc
	found, err := f.Load(&got)
	if err != nil {
		t.Fatalf("a first run came out as an error: %v", err)
	}
	if found {
		t.Error("it found something in a file that is not there")
	}
}

func TestThePasswordsAreNotInTheFileInPlainSight(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	f, _ := Open(path, key(t), nil)
	if err := f.Save(doc{Version: 1, Secrets: []string{"hunter2"}}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw[:len(magic)]) != string(magic) {
		t.Error("the file does not say what it is")
	}
	for _, secret := range []string{"hunter2", "secrets", "version"} {
		if contains(raw, secret) {
			t.Errorf("%q is readable in the file", secret)
		}
	}
}

func TestTwoWritesOfTheSameThingDifferOnTheDisk(t *testing.T) {
	// A fresh nonce every time. Two identical files would say that nothing had
	// changed between them, which is itself something to know.
	path := filepath.Join(t.TempDir(), "state.json")
	f, _ := Open(path, key(t), nil)
	f.Save(doc{Version: 1, Secrets: []string{"same"}})
	first, _ := os.ReadFile(path)
	f.Save(doc{Version: 1, Secrets: []string{"same"}})
	second, _ := os.ReadFile(path)
	if string(first) == string(second) {
		t.Error("two writes of the same state produced the same bytes")
	}
}

func TestTheFileIsOnlyReadableByItsOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	f, _ := Open(path, key(t), nil)
	f.Save(doc{Version: 1})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("the file holding the passwords is mode %o, want 600", perm)
	}
}

func TestTheWrongKeyIsRefusedAndTheFileIsKept(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	f, _ := Open(path, key(t), nil)
	f.Save(doc{Version: 1, Secrets: []string{"hunter2"}})

	other, _ := Open(path, key(t), nil)
	var got doc
	if _, err := other.Load(&got); err == nil {
		t.Fatal("a file written under a different key opened anyway")
	}
	// Going back to an older binary for an afternoon should not destroy what
	// the newer one was holding, and an account lost here is lost for good.
	if _, err := os.Stat(path + ".unreadable"); err != nil {
		t.Errorf("the file was not kept: %v", err)
	}
}

func TestAnEditedFileIsRefusedRatherThanHalfBelieved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	k := key(t)
	f, _ := Open(path, k, nil)
	f.Save(doc{Version: 1, Secrets: []string{"hunter2"}})

	raw, _ := os.ReadFile(path)
	raw[len(raw)-1] ^= 0xff
	os.WriteFile(path, raw, 0o600)

	again, _ := Open(path, k, nil)
	var got doc
	if _, err := again.Load(&got); err == nil {
		t.Fatal("a file somebody had edited was read as if it were sound")
	}
}

func TestTheKeyIsMadeOnceAndThenReused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.key")
	t.Setenv(KeyEnv, "")

	first, created, err := LoadKey(path)
	if err != nil || !created {
		t.Fatalf("first run: created=%v err=%v", created, err)
	}
	if len(first) != KeySize {
		t.Fatalf("the key is %d bytes", len(first))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("the key file is mode %o, want 600", perm)
	}

	again, created, err := LoadKey(path)
	if err != nil || created {
		t.Fatalf("second run: created=%v err=%v", created, err)
	}
	if string(again) != string(first) {
		t.Error("the second run got a different key, which loses everything written under the first")
	}
}

func TestTheEnvironmentWinsOverTheFile(t *testing.T) {
	// A machine that can supply the key without writing it down should not
	// have a copy of it lying beside the state.
	dir := t.TempDir()
	path := filepath.Join(dir, "state.key")
	t.Setenv(KeyEnv, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	k, created, err := LoadKey(path)
	if err != nil || created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if len(k) != KeySize {
		t.Errorf("the key is %d bytes", len(k))
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a key file was written even though the key came from the environment")
	}
}

func TestAKeyThatIsNotAKeyIsRefused(t *testing.T) {
	t.Setenv(KeyEnv, "not base64 at all")
	if _, _, err := LoadKey(filepath.Join(t.TempDir(), "state.key")); err == nil {
		t.Error("a key that is not base64 was accepted")
	}
	t.Setenv(KeyEnv, "AAAA")
	if _, _, err := LoadKey(filepath.Join(t.TempDir(), "state.key")); err == nil {
		t.Error("a key of the wrong length was accepted")
	}
}

func contains(haystack []byte, needle string) bool {
	n := []byte(needle)
	for i := 0; i+len(n) <= len(haystack); i++ {
		if string(haystack[i:i+len(n)]) == needle {
			return true
		}
	}
	return false
}
