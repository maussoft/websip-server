package main

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSettingsFromAFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "websip.conf")
	parse := func(text string, args ...string) (addr, from string, push bool, ring time.Duration, err error) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		set := flag.NewFlagSet("test", flag.ContinueOnError)
		set.SetOutput(io.Discard)
		a, f := set.String("addr", ":8080", ""), set.String("mail-from", "", "")
		p, r := set.Bool("push", true, ""), set.Duration("ring", time.Second, "")
		err = parseSettings(set, append([]string{"-config", path}, args...))
		return *a, *f, *p, *r, err
	}

	const text = "# a comment\r\n\naddr = :1\nmail-from = \"web#sip\" <a=b@example.com>\npush=false\nring = 45s\n"
	addr, from, push, ring, err := parse(text, "-addr", ":2")
	if err != nil || addr != ":2" || from != `"web#sip" <a=b@example.com>` || push || ring != 45*time.Second {
		t.Errorf("read %q %q %v %v %v", addr, from, push, ring, err)
	}

	for text, want := range map[string]string{
		"\nadr = :1":           `line 2: there is no setting "adr"`,
		"config = other":       "there is no setting",
		"push":                 "want name = value",
		"ring = soon":          "is not a value for ring",
		"addr = :1\naddr = :2": "twice",
	} {
		if _, _, _, _, err := parse(text); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q gave %v", text, err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	set := flag.NewFlagSet("test", flag.ContinueOnError)
	if err := parseSettings(set, []string{"-config", path}); err == nil {
		t.Error("a file that is not there was passed over")
	}
}

func TestSecretsOnlyComeFromAFileThatOthersCannotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "websip.conf")
	if err := os.WriteFile(path, []byte("resend-key = abc=\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parse := func(args ...string) (string, error) {
		set := flag.NewFlagSet("test", flag.ContinueOnError)
		set.SetOutput(io.Discard)
		key := set.String("resend-key", "", "")
		err := parseSettings(set, args)
		return *key, err
	}
	if key, err := parse("-config", path); err != nil || key != "abc=" {
		t.Errorf("read %q, %v", key, err)
	}
	if _, err := parse("-resend-key", "abc="); err == nil {
		t.Error("a secret was taken from the command line")
	} else if strings.Contains(err.Error(), "abc") {
		t.Errorf("the secret is in the error: %v", err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := parse("-config", path); err == nil || strings.Contains(err.Error(), "abc") {
		t.Errorf("with a file everybody can read it got %v", err)
	}
}

func TestTheListOfServers(t *testing.T) {
	got, err := parseServers(" 100=Websip.example.com, 101 = chat.example.org:8443,")
	if err != nil || len(got) != 2 || got["100"] != "websip.example.com" || got["101"] != "chat.example.org:8443" {
		t.Errorf("read %v, %v", got, err)
	}
	if got, err := parseServers(""); err != nil || len(got) != 0 {
		t.Errorf("read %v, %v", got, err)
	}
	for _, list := range []string{
		"chat.example.org", "10=a.example", "010=a.example", "100=", "100=https://a.example", "100=a.example/ws",
		"100=a b", "100=a.example:", "100=a.example:99999", "100=me@a.example", "100=a.example,100=b.example", "100=a.example,101=A.example",
	} {
		if got, err := parseServers(list); err == nil {
			t.Errorf("%q was read as %v", list, got)
		}
	}
}
