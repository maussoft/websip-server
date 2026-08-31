package sip

import "net"

// Tracer, when a Handler implements it, is handed every SIP message this phone
// sends and receives.
//
// A registration that is refused, a call that is rejected and a provider that
// answers nothing at all look identical from outside: the phone is not
// working. The messages are the only place the difference is written down, so
// they go somewhere a person can read them rather than only into a log file on
// a server.
type Tracer interface {
	// Trace is called on the phone's own goroutine, so it must not block and
	// must not call back into the phone.
	Trace(out bool, m *Message)
}

// traced wraps a transport so that everything leaving the phone is seen. What
// arrives is traced where it is received, which is the one place every
// incoming message passes through.
type traced struct {
	Transport
	trace func(out bool, m *Message)
}

func (t traced) Send(m *Message, to net.Addr) error {
	t.trace(true, m)
	return t.Transport.Send(m, to)
}
