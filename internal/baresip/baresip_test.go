package baresip

import (
	"strings"
	"testing"
)

func TestParseTheOrdinaryLine(t *testing.T) {
	a, err := Parse(`"Front desk" <sip:1001:secret@pbx.example.com;transport=tcp>;auth_user=1001x;regint=600`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if a.Name != "Front desk" {
		t.Errorf("name = %q", a.Name)
	}
	if a.User != "1001" || a.Password != "secret" {
		t.Errorf("user = %q, password = %q", a.User, a.Password)
	}
	if a.Domain != "pbx.example.com" || a.Host != "pbx.example.com" || a.Port != 5060 {
		t.Errorf("domain = %q, host = %q, port = %d", a.Domain, a.Host, a.Port)
	}
	if a.Transport != "tcp" {
		t.Errorf("transport = %q", a.Transport)
	}
	if a.AuthUser != "1001x" {
		t.Errorf("auth user = %q", a.AuthUser)
	}
	if a.RegInterval != 600 || !a.Registers() {
		t.Errorf("regint = %d", a.RegInterval)
	}
	if a.Label() != "Front desk" {
		t.Errorf("label = %q", a.Label())
	}
}

func TestParseTheLeastThatWorks(t *testing.T) {
	a, err := Parse("sip:1001:secret@pbx.example.com")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if a.Transport != "udp" || a.Port != 5060 || a.RegInterval != 300 {
		t.Errorf("defaults not applied: %+v", a)
	}
	// With no name of its own an account is known by its address.
	if a.Label() != "sip:1001@pbx.example.com" {
		t.Errorf("label = %q", a.Label())
	}
}

func TestParseNameWithoutQuotes(t *testing.T) {
	a, err := Parse(`Front desk <sip:1001@pbx.example.com>`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if a.Name != "Front desk" {
		t.Errorf("name = %q", a.Name)
	}
}

func TestParsePasswordOutOfTheParameter(t *testing.T) {
	// auth_pass is where baresip puts a password that is not in the URI, and
	// it wins over one that is.
	a, err := Parse(`<sip:1001:wrong@pbx.example.com>;auth_pass=right`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if a.Password != "right" {
		t.Errorf("password = %q", a.Password)
	}
}

func TestParseOutboundProxy(t *testing.T) {
	a, err := Parse(`<sip:1001:s@example.com>;outbound="sip:proxy.example.net:5080;transport=tcp"`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	// The domain is who you are; the proxy is only where the packets go.
	if a.Domain != "example.com" {
		t.Errorf("domain = %q", a.Domain)
	}
	if a.Host != "proxy.example.net" || a.Port != 5080 {
		t.Errorf("host = %q, port = %d", a.Host, a.Port)
	}
	if a.Transport != "tcp" {
		t.Errorf("transport = %q", a.Transport)
	}
}

func TestParsePortInTheAddress(t *testing.T) {
	a, err := Parse("sip:1001@pbx.example.com:5062")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if a.Host != "pbx.example.com" || a.Port != 5062 {
		t.Errorf("host = %q, port = %d", a.Host, a.Port)
	}
}

func TestParseOutboundOnlyLine(t *testing.T) {
	a, err := Parse("<sip:1001:s@pbx.example.com>;regint=0")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if a.Registers() {
		t.Error("regint=0 should not register")
	}
}

func TestParseCodecPreference(t *testing.T) {
	a, err := Parse("<sip:1@pbx.example.com>;audio_codecs=opus/48000/2,PCMA,pcmu")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if strings.Join(a.Codecs, ",") != "opus,pcma,pcmu" {
		t.Errorf("codecs = %v", a.Codecs)
	}
}

func TestParseRefusesWhatItCannotDo(t *testing.T) {
	// Each of these would otherwise come up looking fine and then not work,
	// which is the one outcome worth refusing a line over.
	for _, line := range []string{
		"<sip:1@pbx.example.com;transport=tls>",
		"sips:1@pbx.example.com",
		"<sip:1@pbx.example.com>;mediaenc=srtp",
		"<sip:1@pbx.example.com>;audio_codecs=g729",
		"<sip:1@pbx.example.com>;regint=soon",
		"<sip:1@pbx.example.com>;transport=sctp",
		`"unclosed <sip:1@pbx.example.com>`,
		"<sip:1@pbx.example.com",
		"sip:pbx.example.com",
		"1001@pbx.example.com",
	} {
		if _, err := Parse(line); err == nil {
			t.Errorf("parsed %q, which cannot work", line)
		}
	}
}

func TestParseWarnsAboutWhatItIgnores(t *testing.T) {
	a, err := Parse("<sip:1@pbx.example.com>;stunserver=stun:example.com;mwi=yes;answermode=auto")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	got := strings.Join(a.Warnings, " ")
	for _, want := range []string{"stunserver", "mwi", "answermode=auto"} {
		if !strings.Contains(got, want) {
			t.Errorf("warnings %q do not mention %q", got, want)
		}
	}
}

func TestParseAllKeepsTheLineThatFailed(t *testing.T) {
	text := "# a comment\n\n" +
		"<sip:1@pbx.example.com>\n" +
		"nonsense\n" +
		`"Two" <sip:2@pbx.example.com>` + "\n"
	got := ParseAll(text)
	if len(got) != 3 {
		t.Fatalf("got %d accounts, want 3", len(got))
	}
	if got[0].Err != nil || got[0].Line != 3 {
		t.Errorf("first: line %d, err %v", got[0].Line, got[0].Err)
	}
	if got[1].Err == nil {
		t.Error("the nonsense line parsed")
	}
	if got[1].Config != "nonsense" {
		t.Errorf("the failed line lost its text: %q", got[1].Config)
	}
	if got[2].Account.Name != "Two" {
		t.Errorf("third: %+v", got[2].Account)
	}
}

func TestParseIPv6Literal(t *testing.T) {
	a, err := Parse("sip:1@[2001:db8::1]:5062")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if a.Host != "[2001:db8::1]" || a.Port != 5062 {
		t.Errorf("host = %q, port = %d", a.Host, a.Port)
	}
}
