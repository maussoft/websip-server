package phone

import (
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mevdschee/websip-server/internal/audio"
)

// fakeBrowser stands in for the page: it speaks the connection interface and
// records what the phone sends it.
type fakeBrowser struct {
	out chan wsMsg

	mu      sync.Mutex
	control []map[string]any
	audio   int
	bytes   int
	kinds   map[byte]int

	closeOnce sync.Once
	closed    chan struct{}
	wake      chan struct{}
}

type wsMsg struct {
	kind Kind
	data []byte
}

func newFakeBrowser() *fakeBrowser {
	return &fakeBrowser{
		out:    make(chan wsMsg, 64),
		kinds:  map[byte]int{},
		closed: make(chan struct{}),
		wake:   make(chan struct{}, 64),
	}
}

func (b *fakeBrowser) say(v any) {
	raw, _ := json.Marshal(v)
	select {
	case b.out <- wsMsg{KindControl, raw}:
	case <-b.closed:
	}
}

func (b *fakeBrowser) sendAudio(kind byte, seq uint32, payload []byte) {
	select {
	case b.out <- wsMsg{KindAudio, audio.Frame(kind, seq, payload)}:
	default:
	}
}

func (b *fakeBrowser) Read() (Kind, []byte, error) {
	select {
	case m := <-b.out:
		return m.kind, m.data, nil
	case <-b.closed:
		return 0, nil, io.EOF
	}
}

func (b *fakeBrowser) SendControl(payload []byte) error {
	b.mu.Lock()
	var m map[string]any
	if json.Unmarshal(payload, &m) == nil {
		b.control = append(b.control, m)
	}
	b.mu.Unlock()
	b.woke()
	return nil
}

func (b *fakeBrowser) SendAudio(payload []byte) error {
	b.mu.Lock()
	if len(payload) > audio.HeaderLen {
		b.audio++
		b.bytes += len(payload)
		b.kinds[payload[0]]++
	}
	b.mu.Unlock()
	b.woke()
	return nil
}

func (b *fakeBrowser) woke() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func (b *fakeBrowser) Ping() error { return nil }
func (b *fakeBrowser) Close(CloseCode, string) error {
	b.closeOnce.Do(func() { close(b.closed) })
	return nil
}
func (b *fakeBrowser) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

// mark notes how much has been said already, so a later wait can ignore it.
// Without it a test that runs two calls matches the first call's messages
// again and passes without ever looking at the second.
func (b *fakeBrowser) mark() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.control)
}

// awaitFrom waits for a control message of the given type that satisfies want,
// looking only at what was said after the mark.
func (b *fakeBrowser) awaitFrom(t *testing.T, from int, typ string, want func(map[string]any) bool, d time.Duration) map[string]any {
	t.Helper()
	deadline := time.After(d)
	seen := from
	for {
		b.mu.Lock()
		msgs := b.control[seen:]
		seen = len(b.control)
		b.mu.Unlock()
		for _, m := range msgs {
			if m["type"] == typ && (want == nil || want(m)) {
				return m
			}
		}
		select {
		case <-b.wake:
		case <-time.After(50 * time.Millisecond):
		case <-deadline:
			b.mu.Lock()
			defer b.mu.Unlock()
			t.Fatalf("no %q within %v after the mark; saw %v", typ, d, b.control[from:])
		}
	}
}

func (b *fakeBrowser) await(t *testing.T, typ string, want func(map[string]any) bool, d time.Duration) map[string]any {
	t.Helper()
	return b.awaitFrom(t, 0, typ, want, d)
}

// account pulls one account out of the last accounts message that has it.
func (b *fakeBrowser) account(t *testing.T, id string, want func(map[string]any) bool, d time.Duration) map[string]any {
	t.Helper()
	var found map[string]any
	b.await(t, "accounts", func(m map[string]any) bool {
		list, _ := m["list"].([]any)
		for _, item := range list {
			a, _ := item.(map[string]any)
			if a == nil || a["id"] != id {
				continue
			}
			if want == nil || want(a) {
				found = a
				return true
			}
		}
		return false
	}, d)
	return found
}

func (b *fakeBrowser) counts() (packets, bytes int, kinds map[byte]int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	k := map[byte]int{}
	for kind, n := range b.kinds {
		k[kind] = n
	}
	return b.audio, b.bytes, k
}

// fakePusher stands in for the notifications: it says whether anybody is
// listening and records what it was asked to tell them.
type fakePusher struct {
	mu    sync.Mutex
	on    bool
	rings []ring
	woke  chan struct{}
}

type ring struct{ phone, name, number, to string }

func newFakePusher(on bool) *fakePusher {
	return &fakePusher{on: on, woke: make(chan struct{}, 8)}
}

func (p *fakePusher) Subscribed(string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.on
}

func (p *fakePusher) Ring(phone, name, number, to string) int {
	p.mu.Lock()
	p.rings = append(p.rings, ring{phone, name, number, to})
	on := p.on
	p.mu.Unlock()
	select {
	case p.woke <- struct{}{}:
	default:
	}
	if on {
		return 1
	}
	return 0
}

func (p *fakePusher) await(t *testing.T, d time.Duration) ring {
	t.Helper()
	select {
	case <-p.woke:
	case <-time.After(d):
		t.Fatalf("nothing was pushed within %v", d)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.rings[len(p.rings)-1]
}

// stop is the notifications going out from under a phone: the browser was
// uninstalled, or somebody switched them off.
func (p *fakePusher) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.on = false
}

func (p *fakePusher) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.rings)
}

// ------------------------------------------------------------- the bench ---

const testPhoneID = "0123456789abcdef"

type bench struct {
	t      *testing.T
	pbx    *testPBX
	m      *Manager
	b      *fakeBrowser
	id     string
	config string
}

func newBench(t *testing.T, id string, rtpLow int) *bench {
	return newBenchWith(t, id, rtpLow, nil)
}

// newBenchWith is newBench with a say in how the manager is configured, for
// the tests about what an account does when the page it belongs to has gone.
func newBenchWith(t *testing.T, id string, rtpLow int, tune func(*Config)) *bench {
	t.Helper()
	level := slog.LevelWarn
	if testing.Verbose() {
		level = slog.LevelInfo
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))

	pbx := newTestPBX(t, "1001", "s3cret")
	cfg := Config{
		Audio:        AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 16000},
		RTPLow:       rtpLow,
		RTPHigh:      rtpLow + 20,
		PingInterval: time.Minute,
		Logger:       log,
	}
	if tune != nil {
		tune(&cfg)
	}
	m := New(cfg)
	t.Cleanup(m.Shutdown)

	bn := &bench{t: t, pbx: pbx, m: m, id: id, config: accountLine(pbx, "Front desk")}

	bn.b = bn.open()
	bn.b.say(map[string]any{"type": "accounts", "config": bn.config})
	got := bn.b.account(t, "0", func(a map[string]any) bool {
		return a["state"] == "registered" || a["state"] == "failed" || a["state"] == "unreadable"
	}, 10*time.Second)
	if got["state"] != "registered" {
		t.Fatalf("the account did not register: %v", got)
	}
	select {
	case <-pbx.registered:
	case <-time.After(5 * time.Second):
		t.Fatal("the switch never saw a registration")
	}
	return bn
}

// accountLine is the baresip line the bench configures: the domain is the
// switch's realm and the packets go to the loopback address it is listening
// on, which is what an outbound proxy is for.
func accountLine(pbx *testPBX, name string) string {
	host, portText, _ := net.SplitHostPort(pbx.addr())
	port, _ := strconv.Atoi(portText)
	return `"` + name + `" <sip:1001:s3cret@` + pbx.realm + `>;outbound="sip:` +
		host + ":" + strconv.Itoa(port) + `"`
}

// open puts a page on the phone and waits for it to be greeted.
func (bn *bench) open() *fakeBrowser {
	bn.t.Helper()
	b := newFakeBrowser()
	go bn.m.Serve(bn.id, b, "127.0.0.1")
	b.await(bn.t, "hello", nil, 3*time.Second)
	return b
}

// reopen is the page coming back, which is what a handset does when it wakes
// up to a notification.
func (bn *bench) reopen() *fakeBrowser {
	bn.t.Helper()
	b := bn.open()
	b.say(map[string]any{"type": "accounts", "config": bn.config})
	bn.b = b
	return b
}

// bindings is how many distinct contacts the switch was asked to hold. One
// registration shared between browsers is one binding; one each is two, and
// two is what a single-binding registrar turns into a stolen line.
func (p *testPBX) bindings() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.contacts)
}

// registrations is how many the manager is actually holding.
func (m *Manager) registrations() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.lines)
}

// join puts a second browser on this bench, with its own phone id.
func (bn *bench) join(id, name string) *fakeBrowser {
	bn.t.Helper()
	b := newFakeBrowser()
	go bn.m.Serve(id, b, "127.0.0.1")
	b.await(bn.t, "hello", nil, 3*time.Second)
	// The same credentials, named differently, which is the case that has to
	// share a registration rather than split it.
	b.say(map[string]any{"type": "accounts", "config": accountLine(bn.pbx, name)})
	b.account(bn.t, "0", func(a map[string]any) bool {
		return a["state"] == "registered" || a["state"] == "failed"
	}, 10*time.Second)
	return b
}

// lineFor is the one registration this bench has, for a test that wants to
// look at it directly.
func (m *Manager) lineFor(t *testing.T) *line {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, l := range m.lines {
		return l
	}
	t.Fatal("there is no registration")
	return nil
}

// holds reports whether the manager still knows about a phone.
func (m *Manager) holds(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.devices[id] != nil
}

// parked reports whether the accounts are standing with no page behind them.
func (m *Manager) parked(id string) bool {
	m.mu.Lock()
	d := m.devices[id]
	m.mu.Unlock()
	if d == nil {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.conn == nil && d.park != nil
}

func waitFor(t *testing.T, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("condition was still false after %v", d)
}

// awaitStatus waits for the phone to answer one of the switch's INVITEs.
func awaitStatus(t *testing.T, bn *bench, want int, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	var seen []int
	for {
		select {
		case code := <-bn.pbx.statuses:
			if code == want {
				return
			}
			seen = append(seen, code)
		case <-deadline:
			t.Fatalf("no %d within %v; saw %v", want, d, seen)
		}
	}
}

// isCall matches a call message in a given state.
func isCall(state string) func(map[string]any) bool {
	return func(m map[string]any) bool { return m["state"] == state }
}

// alaw is a frame of A-law silence, which is what a browser on a telephone
// call sends.
func alaw(ms int) []byte {
	b := make([]byte, 8*ms)
	for i := range b {
		b[i] = 0xd5
	}
	return b
}

// contains is here so a test can say what it means about a sentence the
// program wrote without pinning the whole sentence.
func contains(s, sub string) bool { return strings.Contains(s, sub) }
