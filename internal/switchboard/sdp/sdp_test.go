package sdp

import (
	"errors"
	"strings"
	"testing"
)

var opts = Options{PlaybackRate: 8000, Bitrate: 16000, FEC: true}

const browserOffer = "v=0\r\n" +
	"o=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\n" +
	"c=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
	"m=audio 40002 RTP/AVP 111 8 0 101\r\n" +
	"a=rtpmap:111 opus/48000/2\r\n" +
	"a=fmtp:111 useinbandfec=1;maxaveragebitrate=24000;stereo=0;sprop-stereo=0\r\n" +
	"a=rtpmap:8 PCMA/8000\r\n" +
	"a=rtpmap:0 PCMU/8000\r\n" +
	"a=rtpmap:101 telephone-event/8000\r\n" +
	"a=fmtp:101 0-16\r\n" +
	"a=ptime:20\r\na=sendrecv\r\n"

func lines(body []byte) []string {
	return strings.Split(strings.TrimSpace(string(body)), "\r\n")
}

func find(body []byte, prefix string) (string, bool) {
	for _, line := range lines(body) {
		if strings.HasPrefix(line, prefix) {
			return line, true
		}
	}
	return "", false
}

func TestRestrictKeepsOnlyOpusAndTheKeypad(t *testing.T) {
	out, media, err := Restrict([]byte(browserOffer), opts)
	if err != nil {
		t.Fatalf("restrict: %v", err)
	}
	if media.OpusPT != 111 || media.DTMFPT != 101 {
		t.Errorf("read opus=%d dtmf=%d, want 111 and 101", media.OpusPT, media.DTMFPT)
	}
	m, _ := find(out, "m=audio")
	if want := "m=audio 40002 RTP/AVP 111 101"; m != want {
		t.Errorf("media line is %q, want %q", m, want)
	}
	for _, gone := range []string{"PCMA", "PCMU", "rtpmap:8 ", "rtpmap:0 "} {
		if strings.Contains(string(out), gone) {
			t.Errorf("%q survived:\n%s", gone, out)
		}
	}
	// Everything that was not about a format it dropped is still there.
	for _, kept := range []string{"v=0", "c=IN IP4 127.0.0.1", "a=ptime:20", "a=sendrecv",
		"a=rtpmap:101 telephone-event/8000", "a=fmtp:101 0-16"} {
		if _, ok := find(out, kept); !ok {
			t.Errorf("%q was thrown away:\n%s", kept, out)
		}
	}
}

func TestRestrictStatesTheTermsInBothDirections(t *testing.T) {
	out, _, err := Restrict([]byte(browserOffer), opts)
	if err != nil {
		t.Fatal(err)
	}
	fmtp, ok := find(out, "a=fmtp:111")
	if !ok {
		t.Fatalf("no format parameters for opus:\n%s", out)
	}
	for _, want := range []string{
		"useinbandfec=1", "maxplaybackrate=8000", "sprop-maxcapturerate=8000",
		"maxaveragebitrate=16000", "stereo=0", "sprop-stereo=0",
	} {
		if !strings.Contains(fmtp, want) {
			t.Errorf("the format parameters do not say %s: %q", want, fmtp)
		}
	}
	// The bitrate the caller asked for is replaced, not kept alongside.
	if strings.Contains(fmtp, "24000") {
		t.Errorf("the caller's own bitrate survived: %q", fmtp)
	}
}

func TestRestrictStatesTheTermsEvenWhenNobodyOfferedAny(t *testing.T) {
	// An offer that names Opus with no fmtp of its own still has to come out
	// asking for eight kilohertz, or there is nothing anywhere that does.
	offer := "v=0\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
		"m=audio 9000 RTP/AVP 96\r\na=rtpmap:96 opus/48000/2\r\na=sendrecv\r\n"
	out, _, err := Restrict([]byte(offer), opts)
	if err != nil {
		t.Fatal(err)
	}
	fmtp, ok := find(out, "a=fmtp:96")
	if !ok {
		t.Fatalf("no format parameters were added:\n%s", out)
	}
	if !strings.Contains(fmtp, "maxplaybackrate=8000") {
		t.Errorf("the added parameters do not narrow the call: %q", fmtp)
	}
	// And it goes after the rtpmap it belongs to, not at the end.
	got := lines(out)
	for i, line := range got {
		if strings.HasPrefix(line, "a=rtpmap:96") {
			if i+1 >= len(got) || !strings.HasPrefix(got[i+1], "a=fmtp:96") {
				t.Errorf("the format parameters are not under their rtpmap:\n%s", out)
			}
		}
	}
}

func TestRestrictRefusesAnOfferWithoutOpus(t *testing.T) {
	offer := "v=0\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
		"m=audio 40002 RTP/AVP 8 0\r\na=rtpmap:8 PCMA/8000\r\na=rtpmap:0 PCMU/8000\r\n"
	_, _, err := Restrict([]byte(offer), opts)
	if !errors.Is(err, ErrNoOpus) {
		t.Fatalf("a G.711 only offer gave %v, want ErrNoOpus", err)
	}
	if !strings.Contains(err.Error(), "PCMA") {
		t.Errorf("the refusal does not say what was offered: %v", err)
	}
}

func TestSomethingCallingItselfOpusAtEightKilohertzIsNotOpus(t *testing.T) {
	// Opus is always clocked at 48000 on the wire whatever bandwidth it uses.
	// A description saying opus/8000 is describing something else, and taking
	// it at its word would set up a call that cannot be decoded.
	offer := "v=0\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\n" +
		"m=audio 40002 RTP/AVP 96\r\na=rtpmap:96 opus/8000\r\n"
	if _, _, err := Restrict([]byte(offer), opts); !errors.Is(err, ErrNoOpus) {
		t.Fatalf("opus/8000 gave %v, want ErrNoOpus", err)
	}
}

func TestAPayloadWithNoRtpmapIsNotOpus(t *testing.T) {
	// Opus has no static payload assignment and never can have one, so a bare
	// number in the m= line cannot be it.
	offer := "v=0\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio 40002 RTP/AVP 8 111\r\n" +
		"a=rtpmap:8 PCMA/8000\r\n"
	if _, _, err := Restrict([]byte(offer), opts); !errors.Is(err, ErrNoOpus) {
		t.Fatalf("an unmapped payload gave %v, want ErrNoOpus", err)
	}
}

func TestRestrictDeclinesEveryOtherStream(t *testing.T) {
	offer := browserOffer + "m=video 40004 RTP/AVP 97\r\na=rtpmap:97 VP8/90000\r\n"
	out, _, err := Restrict([]byte(offer), opts)
	if err != nil {
		t.Fatal(err)
	}
	video, ok := find(out, "m=video")
	if !ok {
		t.Fatalf("the video stream was removed rather than declined:\n%s", out)
	}
	if want := "m=video 0 RTP/AVP 97"; video != want {
		t.Errorf("video line is %q, want %q", video, want)
	}
}

func TestRestrictLeavesTheAddressAlone(t *testing.T) {
	// The two telephones send audio to each other. Rewriting where it goes is
	// the one thing this must never do.
	out, media, err := Restrict([]byte(browserOffer), opts)
	if err != nil {
		t.Fatal(err)
	}
	if media.Address != "127.0.0.1" || media.Port != 40002 {
		t.Errorf("read the stream as %s:%d, want 127.0.0.1:40002", media.Address, media.Port)
	}
	if _, ok := find(out, "c=IN IP4 127.0.0.1"); !ok {
		t.Errorf("the connection address was changed:\n%s", out)
	}
}

func TestRestrictReadsTheDirection(t *testing.T) {
	held := strings.Replace(browserOffer, "a=sendrecv", "a=sendonly", 1)
	out, media, err := Restrict([]byte(held), opts)
	if err != nil {
		t.Fatal(err)
	}
	if media.Direction != "sendonly" {
		t.Errorf("direction came out %q, want sendonly", media.Direction)
	}
	if _, ok := find(out, "a=sendonly"); !ok {
		t.Errorf("the direction was not carried through:\n%s", out)
	}
}

func TestRestrictTakesADescriptionWithNoAudioAsNoCall(t *testing.T) {
	offer := "v=0\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=video 40004 RTP/AVP 97\r\n"
	if _, _, err := Restrict([]byte(offer), opts); !errors.Is(err, ErrNoAudio) {
		t.Fatalf("a description with no audio gave %v, want ErrNoAudio", err)
	}
}

func TestRestrictTakesBareNewlines(t *testing.T) {
	// Nothing well behaved sends them, but a description that arrives with
	// them is still a description, and refusing one only makes a call fail for
	// a reason nobody can see.
	out, _, err := Restrict([]byte(strings.ReplaceAll(browserOffer, "\r\n", "\n")), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "\r\n") {
		t.Error("the description did not come back with the line endings the wire wants")
	}
}
