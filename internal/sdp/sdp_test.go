package sdp

import (
	"strings"
	"testing"
)

const asteriskOffer = "v=0\r\n" +
	"o=root 1799 1799 IN IP4 192.168.1.10\r\n" +
	"s=Asterisk PBX 18.10.0\r\n" +
	"c=IN IP4 192.168.1.10\r\n" +
	"t=0 0\r\n" +
	"m=audio 14022 RTP/AVP 8 0 3 101\r\n" +
	"a=rtpmap:8 PCMA/8000\r\n" +
	"a=rtpmap:0 PCMU/8000\r\n" +
	"a=rtpmap:101 telephone-event/8000\r\n" +
	"a=fmtp:101 0-16\r\n" +
	"a=ptime:20\r\n" +
	"a=maxptime:150\r\n" +
	"a=sendrecv\r\n"

func TestParseOffer(t *testing.T) {
	s, err := Parse([]byte(asteriskOffer))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	m, ok := s.Audio()
	if !ok {
		t.Fatal("no audio stream")
	}
	if m.Port != 14022 || m.Ptime != 20 || m.Direction != "sendrecv" {
		t.Errorf("stream: %+v", m)
	}
	if got := s.ConnectionAddress(m); got != "192.168.1.10" {
		t.Errorf("address: %q", got)
	}
	// Payload type 3 is GSM, which has no rtpmap here: the static assignments
	// of RFC 3551 have to fill it in or it looks like an unknown codec.
	if f, ok := m.Format(3); !ok || f.Name != "GSM" {
		t.Errorf("static payload 3 should be GSM, got %+v", f)
	}
	if f, ok := m.FindByName("telephone-event", 8000); !ok || f.Payload != 101 || f.FMTP != "0-16" {
		t.Errorf("telephone-event: %+v", f)
	}
	if _, ok := m.FindByName("opus", 48000); ok {
		t.Error("this offer has no opus in it")
	}
	// Preference order is the order on the m= line, not the rtpmap order.
	if m.Payloads[0] != 8 {
		t.Errorf("first choice should be A-law, got %d", m.Payloads[0])
	}
}

func TestParseMediaLevelAddressWins(t *testing.T) {
	raw := "v=0\r\nc=IN IP4 10.0.0.1\r\nt=0 0\r\n" +
		"m=audio 5000 RTP/AVP 0\r\nc=IN IP4 10.0.0.2\r\na=recvonly\r\n"
	s, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	m, _ := s.Audio()
	if got := s.ConnectionAddress(m); got != "10.0.0.2" {
		t.Errorf("the stream's own address wins: got %q", got)
	}
	if m.Sends() {
		t.Error("recvonly means the far end sends nothing")
	}
	if !m.Receives() {
		t.Error("recvonly still listens")
	}
}

func TestHoldIsRecognised(t *testing.T) {
	raw := "v=0\r\nc=IN IP4 10.0.0.1\r\nt=0 0\r\na=sendonly\r\nm=audio 5000 RTP/AVP 0\r\n"
	s, err := Parse([]byte(raw))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	m, _ := s.Audio()
	// A session level direction applies to every stream under it.
	if m.Receives() {
		t.Error("sendonly at session level means the far end is not listening")
	}
}

func TestBuildOffer(t *testing.T) {
	out := string(Offer{
		Address:   "203.0.113.7",
		Port:      40000,
		SessionID: 1,
		Version:   1,
		Ptime:     20,
		Formats: []Format{
			{Payload: 111, Name: "opus", Rate: 48000, Channels: 2, FMTP: "stereo=0"},
			{Payload: 8, Name: "PCMA", Rate: 8000},
			{Payload: 101, Name: "telephone-event", Rate: 8000, FMTP: "0-16"},
		},
	}.Build())

	for _, want := range []string{
		"m=audio 40000 RTP/AVP 111 8 101\r\n",
		"a=rtpmap:111 opus/48000/2\r\n",
		"a=fmtp:111 stereo=0\r\n",
		"a=rtpmap:8 PCMA/8000\r\n", // no channel count for a mono static type
		"a=ptime:20\r\n",
		"a=sendrecv\r\n",
		"c=IN IP4 203.0.113.7\r\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// What we build has to survive our own parser, or an answer to it cannot
	// be matched against it.
	s, err := Parse([]byte(out))
	if err != nil {
		t.Fatalf("our own offer does not parse: %v", err)
	}
	if m, _ := s.Audio(); len(m.Payloads) != 3 {
		t.Errorf("round trip lost a payload type: %v", m.Payloads)
	}
}

func TestParseRejectsNonsense(t *testing.T) {
	for _, raw := range []string{"", "v=0\r\n", "not sdp at all"} {
		if _, err := Parse([]byte(raw)); err == nil {
			t.Errorf("expected %q to be refused", raw)
		}
	}
}
