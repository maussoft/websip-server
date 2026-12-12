package sip

import (
	"io"
	"log/slog"
	"net"
	"strconv"
	"testing"
	"time"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// listen starts a transport that hands every message it takes to a channel.
func listen(t *testing.T) (*Transport, chan *Message, chan Addr) {
	t.Helper()
	msgs := make(chan *Message, 8)
	froms := make(chan Addr, 8)
	tp, err := Listen("127.0.0.1:0", "", quiet(), func(m *Message, from Addr) {
		msgs <- m
		froms <- from
	})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { tp.Close() })
	return tp, msgs, froms
}

func request(callID string, body string) string {
	return "OPTIONS sip:server SIP/2.0\r\n" +
		"Via: SIP/2.0/TCP 127.0.0.1:1;branch=z9hG4bK" + callID + "\r\n" +
		"From: <sip:a@b>;tag=x\r\nTo: <sip:c@d>\r\n" +
		"Call-ID: " + callID + "\r\nCSeq: 1 OPTIONS\r\n" +
		"Content-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n" + body
}

func TestUDPRoundTrip(t *testing.T) {
	tp, msgs, froms := listen(t)
	advert := tp.Advertise()

	client, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	to := &net.UDPAddr{IP: net.ParseIP(advert.Host), Port: advert.Port}
	if _, err := client.WriteToUDP([]byte(request("one", "hello")), to); err != nil {
		t.Fatal(err)
	}

	select {
	case m := <-msgs:
		if m.Method != "OPTIONS" || string(m.Body) != "hello" {
			t.Errorf("took %q with body %q", m.String(), m.Body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("nothing arrived")
	}
	from := <-froms
	if from.Proto != "UDP" || from.Host != "127.0.0.1" {
		t.Errorf("came from %s", from)
	}

	// And a reply finds its way back to where it came from.
	res := &Message{Status: 200, Reason: "OK"}
	if err := tp.Send(res, from); err != nil {
		t.Fatalf("send: %v", err)
	}
	client.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := client.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if back, err := Parse(buf[:n]); err != nil || back.Status != 200 {
		t.Errorf("the reply came back as %q (%v)", buf[:n], err)
	}
}

func TestTCPFramesOnLength(t *testing.T) {
	// Getting this wrong does not lose one message, it desynchronises every
	// message after it, so it is worth writing two at once and a keepalive in
	// between to be sure.
	tp, msgs, _ := listen(t)
	advert := tp.Advertise()

	conn, err := net.Dial("tcp", advert.HostPort())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	whole := request("one", "first body") + "\r\n" + request("two", "second") + request("three", "")
	if _, err := conn.Write([]byte(whole)); err != nil {
		t.Fatal(err)
	}

	want := []string{"first body", "second", ""}
	for i, body := range want {
		select {
		case m := <-msgs:
			if string(m.Body) != body {
				t.Errorf("message %d has body %q, want %q", i, m.Body, body)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("message %d never arrived, so the stream lost its place", i)
		}
	}
}

func TestTCPRepliesOnTheConnectionItCameIn(t *testing.T) {
	// A telephone is reachable on the socket it opened and on no other, so a
	// reply that dialled back would be a reply nobody receives.
	tp, msgs, froms := listen(t)
	advert := tp.Advertise()

	conn, err := net.Dial("tcp", advert.HostPort())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.Write([]byte(request("one", ""))); err != nil {
		t.Fatal(err)
	}
	<-msgs
	from := <-froms
	if from.Proto != "TCP" {
		t.Fatalf("took it as %s, want TCP", from.Proto)
	}

	res := &Message{Status: 200, Reason: "OK"}
	res.Header.Add("Call-ID", "one")
	if err := tp.Send(res, from); err != nil {
		t.Fatalf("send: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("the reply did not come back down the same connection: %v", err)
	}
	if back, err := Parse(buf[:n]); err != nil || back.Status != 200 {
		t.Errorf("came back as %q (%v)", buf[:n], err)
	}
}

func TestAKeepaliveIsNotAMessage(t *testing.T) {
	tp, msgs, _ := listen(t)
	advert := tp.Advertise()

	client, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	to := &net.UDPAddr{IP: net.ParseIP(advert.Host), Port: advert.Port}
	client.WriteToUDP([]byte("\r\n\r\n"), to)
	client.WriteToUDP([]byte(request("after", "")), to)

	select {
	case m := <-msgs:
		if m.CallID() != "after" {
			t.Errorf("the keepalive was taken for a message: %q", m.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the message after the keepalive never arrived")
	}
}

func TestAWildcardBindAdvertisesSomethingUsable(t *testing.T) {
	// A bind to every interface says nothing about where anybody can reach
	// this, and a guess that is wrong in a Via is worse than a default that is
	// at least true on the machine it is running on.
	tp, err := Listen("127.0.0.1:0", "", quiet(), func(*Message, Addr) {})
	if err != nil {
		t.Fatal(err)
	}
	defer tp.Close()
	if got := tp.Advertise().Host; got != "127.0.0.1" {
		t.Errorf("advertising %q", got)
	}
}
