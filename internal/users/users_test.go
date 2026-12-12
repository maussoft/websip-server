package users

import (
	"errors"
	"strings"
	"testing"
)

func store(t *testing.T, max int) *Store {
	t.Helper()
	return New("ws.belfabriek.app", max, nil)
}

func TestAMintedExtensionIsSixDigits(t *testing.T) {
	s := store(t, 0)
	for i := 0; i < 200; i++ {
		u, err := s.Mint("")
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		if len(u.Extension) != 6 {
			t.Fatalf("minted %q, which is not six digits", u.Extension)
		}
		if u.Extension[0] == '0' {
			t.Fatalf("minted %q, which anything treating it as a number would shorten", u.Extension)
		}
		if !ValidExtension(u.Extension) {
			t.Fatalf("minted %q, which this package says is not an extension", u.Extension)
		}
	}
}

func TestMintedExtensionsAreDistinct(t *testing.T) {
	s := store(t, 0)
	seen := map[string]bool{}
	for i := 0; i < 500; i++ {
		u, err := s.Mint("")
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		if seen[u.Extension] {
			t.Fatalf("%s was handed out twice", u.Extension)
		}
		seen[u.Extension] = true
	}
	if s.Count() != 500 {
		t.Errorf("the store holds %d, want 500", s.Count())
	}
}

func TestMintedPasswordsAreDistinctAndNotGuessable(t *testing.T) {
	s := store(t, 0)
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		u, _ := s.Mint("")
		if len(u.Password) < 20 {
			t.Fatalf("password %q is short enough to be worth trying", u.Password)
		}
		if strings.Contains(u.Password, u.Extension) {
			t.Fatalf("the password contains the extension: %q", u.Password)
		}
		if seen[u.Password] {
			t.Fatal("the same password was handed out twice")
		}
		seen[u.Password] = true
	}
}

func TestAnAccountWithNoNameIsKnownByItsNumber(t *testing.T) {
	s := store(t, 0)
	u, _ := s.Mint("   ")
	if u.Name != u.Extension {
		t.Errorf("name is %q, want the extension %q", u.Name, u.Extension)
	}
}

func TestTheStoreCanBeFull(t *testing.T) {
	s := store(t, 2)
	s.Mint("")
	s.Mint("")
	if _, err := s.Mint(""); !errors.Is(err, ErrFull) {
		t.Fatalf("minting past the limit gave %v, want ErrFull", err)
	}
}

func TestValidExtension(t *testing.T) {
	for _, good := range []string{"100000", "999999", "482913"} {
		if !ValidExtension(good) {
			t.Errorf("%q was refused", good)
		}
	}
	for _, bad := range []string{"", "12345", "1234567", "012345", "10000a", "1000 0"} {
		if ValidExtension(bad) {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestTheAccountLineIsTheOneBaresipWrites(t *testing.T) {
	s := store(t, 0)
	u, _ := s.Mint("Front desk")
	line := u.AccountLine("ws.belfabriek.app", "udp", "sip:127.0.0.1:5060", 300)

	want := `"Front desk" <sip:` + u.Extension + ":" + u.Password + "@ws.belfabriek.app>" +
		`;regint=300;outbound="sip:127.0.0.1:5060";audio_codecs=opus`
	if line != want {
		t.Errorf("wrote\n  %s\nwant\n  %s", line, want)
	}
}

func TestTheAccountLineNamesTheTransportOnlyWhenItIsNotTheDefault(t *testing.T) {
	s := store(t, 0)
	u, _ := s.Mint("x")
	if got := u.AccountLine("d", "udp", "", 300); strings.Contains(got, "transport=") {
		t.Errorf("udp is the default and does not need saying: %s", got)
	}
	if got := u.AccountLine("d", "tcp", "", 300); !strings.Contains(got, ";transport=tcp>") {
		t.Errorf("tcp was not written into the URI: %s", got)
	}
}

func TestLookupAndPassword(t *testing.T) {
	s := store(t, 0)
	u, _ := s.Mint("x")
	if got, ok := s.Lookup(u.Extension); !ok || got.Password != u.Password {
		t.Error("the account did not come back the way it went in")
	}
	if pass, ok := s.Password(u.Extension); !ok || pass != u.Password {
		t.Error("the password did not come back")
	}
	if _, ok := s.Password("999999"); ok {
		t.Error("an extension nobody has has a password")
	}
}

func TestDeleteAndDirty(t *testing.T) {
	s := store(t, 0)
	u, _ := s.Mint("x")
	if !s.Dirty() {
		t.Error("minting an account did not mark the store as worth writing")
	}
	s.Clean()
	if s.Dirty() {
		t.Error("the store is still dirty after being written")
	}
	if !s.Delete(u.Extension) {
		t.Error("could not delete the account")
	}
	if !s.Dirty() {
		t.Error("deleting an account did not mark the store as worth writing")
	}
	if s.Delete(u.Extension) {
		t.Error("deleting it twice said it worked twice")
	}
}
