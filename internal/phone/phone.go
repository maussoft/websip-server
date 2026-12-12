// Package phone is the telephone: browsers, the SIP accounts registered on
// their behalf, and the calls those accounts carry.
//
// A page opens a single WebSocket and everything travels on it. The accounts
// go up it as the baresip lines the person typed; the registrations, the SIP
// log and the caller id come back down it; and while a call is up the same
// socket carries the audio. There is no second browser anywhere in this
// program: a call is always between a page and a telephone network.
//
// An account is registered once, not once per browser. Two devices given the
// same credentials share one registration and both ring, because the
// alternative is what a registrar does with two bindings it will not both
// keep: the second one to arrive takes the binding, the first goes stale, and
// nothing anywhere says so. One registration cannot be stolen from itself.
//
// No audio is decoded here. When the far end speaks Opus its packets are the
// same packets the browser already sends, so they are handed straight across.
// When it speaks G.711, as most of the telephone network does, the payload is
// forwarded untouched and the browser does the companding, which is a lookup
// table and a resampler and needs no library. The server offers every codec it
// can carry and forwards whichever the far end picked; it never converts one
// into another.
package phone

import (
	"context"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mevdschee/websip-server/internal/audio"
	"github.com/mevdschee/websip-server/internal/baresip"
)

// Config is how the operator, rather than the browser, sets the server up.
type Config struct {
	Audio       AudioConfig
	RTPLow      int    // lowest UDP port to put call audio on
	RTPHigh     int    // highest
	PublicHost  string // override for the address put in SDP and Contact
	MaxAccounts int    // how many accounts one browser may configure
	// MaxPhones is how many browsers may hold accounts at once, and zero is
	// no limit. An idle phone is a socket, a few hundred bytes and a
	// registration refreshed every few minutes, so the honest ceiling is the
	// machine's rather than a number chosen in advance.
	MaxPhones    int
	PingInterval time.Duration
	Logger       *slog.Logger

	// Park is how long an account stays registered after the last browser
	// using it has closed. It is what lets a call reach a telephone that is
	// not open: the registration is still standing, so the call still arrives,
	// and Pusher is what wakes the handset to take it. An account with nobody
	// subscribed to wake is given up at once whatever this says, because
	// holding it would only mean ringing pages that never open.
	Park time.Duration

	// RingWait is how long an incoming call is held ringing while the browsers
	// that were pushed come back to answer it.
	RingWait time.Duration

	// Minter is where a telephone that arrives with no account gets one.
	// Nil means it simply has none, which is what this server did before
	// there was anywhere to ask, and is still what happens when the account
	// server is not running.
	Minter Minter

	// Pusher wakes a browser that is not on the other end of a socket, or is
	// but is asleep. Nil means a call can only ring a page that is open.
	Pusher Pusher
}

// Minter is the account server seen from here: somewhere to get a telephone
// number for a browser that turned up without one.
type Minter interface {
	// Mint returns one account as a baresip line. The name is the caller id
	// to put on it, and may be empty. from is the address of the browser it
	// is for, which is what a limit on handing them out has to go by.
	Mint(ctx context.Context, name, from string) (string, error)
}

// Pusher is the notification service seen from here.
type Pusher interface {
	// Subscribed reports whether this browser has asked to be told. An
	// account with nobody to wake is not worth keeping registered.
	Subscribed(phone string) bool
	// Ring notifies them all, and reports how many it went to. Zero means
	// there is nothing out there listening.
	//
	// The caller id says who the call is from; the account's name says which
	// of this telephone's lines it came in on. A person with several of them
	// needs both before deciding whether to answer.
	Ring(phone, name, number, to string) int
}

// Manager owns every browser and every registration.
type Manager struct {
	cfg Config
	log *slog.Logger

	// One lock over both maps. A registration is shared between browsers, so
	// the two are never independent: everything that adds or removes a member
	// touches both, and a call arriving reads across them.
	mu      sync.Mutex
	devices map[string]*Device
	lines   map[string]*line
	// closed is set once by Shutdown. An account still being minted or started
	// at that moment must not put a registration up that nobody will take down.
	closed bool
}

// New creates a manager. Nothing registers anywhere until a browser asks.
func New(cfg Config) *Manager {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Audio.SampleRate == 0 {
		cfg.Audio = AudioConfig{SampleRate: 48000, Channels: 1, FrameMs: 20, Bitrate: 16000}
	}
	if cfg.RTPLow <= 0 {
		cfg.RTPLow, cfg.RTPHigh = 40000, 40200
	}
	if cfg.MaxAccounts <= 0 {
		cfg.MaxAccounts = 10
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = 10 * time.Second
	}
	if cfg.RingWait <= 0 {
		cfg.RingWait = 30 * time.Second
	}
	return &Manager{
		cfg: cfg, log: cfg.Logger,
		devices: map[string]*Device{},
		lines:   map[string]*line{},
	}
}

// Audio reports the encoding the browser is told to use.
func (m *Manager) Audio() AudioConfig { return m.cfg.Audio }

// MaxAccounts reports how many accounts one browser may configure.
func (m *Manager) MaxAccounts() int { return m.cfg.MaxAccounts }

// Serve runs one browser's connection until it disconnects. It blocks.
//
// The id identifies the browser rather than the connection. A handset that
// moves from wifi to mobile data reconnects long before the server has
// noticed the old connection is dead, and with the id it takes its own phone
// back, accounts and all, instead of arriving as a stranger.
//
// from is the address the browser is at, as near as can be told. It is what
// new accounts are rationed by, and it is not always the far end of the
// connection, because there may be a proxy there.
func (m *Manager) Serve(id string, conn Conn, from string) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		conn.Close(CloseGone, "this server is going away")
		return
	}
	dev := m.devices[id]
	if dev == nil {
		if m.cfg.MaxPhones > 0 && len(m.devices) >= m.cfg.MaxPhones {
			m.mu.Unlock()
			conn.Close(CloseFull, "this server is full")
			return
		}
		dev = newDevice(m, id)
		m.devices[id] = dev
	}
	m.mu.Unlock()

	b := newBrowser(dev, conn)
	b.from = from
	dev.attach(b)
	go b.writeControl(m.cfg.PingInterval)
	go b.writeAudio()
	b.readLoop()
	dev.detach(b)
}

// Shutdown unregisters every account, so the servers stop sending calls at a
// process that is going away.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	m.closed = true
	devices := make([]*Device, 0, len(m.devices))
	for _, d := range m.devices {
		devices = append(devices, d)
	}
	lines := make([]*line, 0, len(m.lines))
	for _, l := range m.lines {
		lines = append(lines, l)
	}
	m.devices = map[string]*Device{}
	m.lines = map[string]*line{}
	m.mu.Unlock()

	for _, d := range devices {
		d.forget()
	}
	var wg sync.WaitGroup
	for _, l := range lines {
		wg.Add(1)
		go func(l *line) { defer wg.Done(); l.stop() }(l)
	}
	wg.Wait()
}

// Unsubscribed is the last way of waking a browser going away: it turned its
// notifications off, or the push service answered that the browser behind the
// subscription is gone.
//
// A closed page is only worth holding accounts for because a call can still
// wake it, so this is the same moment as a page closing on a phone that never
// subscribed, and it ends the same way rather than waiting out the rest of
// Park. Half a year of a registration standing for a telephone that cannot be
// made to ring is half a year of callers hearing that it is unavailable
// instead of going wherever the account would otherwise have sent them.
//
// A phone with a page open keeps everything: there is a person on the other
// end of it, and notifications are not the only way to reach them.
func (m *Manager) Unsubscribed(id string) {
	m.mu.Lock()
	d := m.devices[id]
	m.mu.Unlock()
	if d == nil {
		return
	}
	d.mu.Lock()
	parked := d.conn == nil && d.park != nil
	d.mu.Unlock()
	// The store is asked again rather than taken at its word, because a
	// handset that has just resubscribed looks from here exactly like one that
	// has stopped, and only one of them should lose its telephone.
	if !parked || d.pushable() {
		return
	}
	d.log.Info("this phone can no longer be woken, giving up its accounts")
	d.forget()
	m.drop(d)
}

// drop forgets a browser that has nothing left to keep it.
func (m *Manager) drop(dev *Device) {
	m.mu.Lock()
	if m.devices[dev.id] == dev {
		delete(m.devices, dev.id)
	}
	m.mu.Unlock()
}

// ---------------------------------------------------------------- a phone --

// Device is one browser: the accounts it configured, the call it is on, and
// the connection to it while there is one.
type Device struct {
	// minting guards against being handed two accounts at once, which a
	// browser that reconnects twice in quick succession would otherwise get.
	minting atomic.Bool

	m   *Manager
	id  string
	log *slog.Logger
	// trace is the SIP log, shared by every account on this phone. One log
	// rather than one per account, because what a person is looking for in it
	// is usually the order things happened in.
	trace *traceLog

	mu       sync.Mutex
	conn     *browser // nil while the page is closed
	accounts []*acct  // this browser's own list, in the order it was typed
	config   string   // the accounts text exactly as the browser last sent it
	call     *call    // the one call this browser can be on
	park     *time.Timer
	// seen is when a browser was last on the other end of this. It is what
	// decides whether the accounts are worth bringing back after a restart:
	// a phone nobody has opened for longer than Park would not have been held
	// anyway, and the file should not resurrect it.
	seen time.Time
}

// acct is one line of one browser's configuration: what that browser calls the
// account, and the registration behind it when there is one.
type acct struct {
	id      string // the index in this browser's list, which it dials with
	num     int    // which line of the config text it came from
	config  string // the line as typed, without any comment marker
	parsed  baresip.Account
	err     error // the line did not read, so nothing was started
	enabled bool  // a line commented out is an account switched off
	// ln is the shared registration, while this account is up. It is atomic
	// because it is filled in as each account joins, by when the line may
	// already be reporting on itself and the phone may be being given up.
	ln atomic.Pointer[line]
}

// label is what this browser calls the account. It is the display name, or
// the address when there is none, and it is per browser: two devices sharing
// one registration may each call it something else.
func (a *acct) label() string {
	if a.err != nil {
		return "line " + itoa(a.num)
	}
	return a.parsed.Label()
}

func newDevice(m *Manager, id string) *Device {
	d := &Device{m: m, id: id, log: m.log.With("phone", short(id)), seen: time.Now()}
	d.trace = newTraceLog(func(l TraceLine) {
		d.send(traceMsg{Type: "sip", Lines: []TraceLine{l}})
	})
	return d
}

// short is enough of an id to follow one phone through a log without putting
// the whole credential in it.
func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// pushable reports whether there is anywhere to wake this browser.
func (d *Device) pushable() bool {
	p := d.m.cfg.Pusher
	return p != nil && d.m.cfg.Park > 0 && p.Subscribed(d.id)
}

// attach takes the new connection, displacing whatever was there.
func (d *Device) attach(b *browser) {
	d.mu.Lock()
	old := d.conn
	d.conn = b
	d.seen = time.Now()
	if d.park != nil {
		d.park.Stop()
		d.park = nil
	}
	accounts := append([]*acct(nil), d.accounts...)
	call := d.call
	d.mu.Unlock()

	if old != nil {
		old.close(CloseTaken, "this phone was opened somewhere else")
	}
	d.log.Info("a browser opened this phone", "addr", b.conn.RemoteAddr())

	b.send(hello{
		Type:        "hello",
		Audio:       d.m.cfg.Audio,
		MaxAccounts: d.m.cfg.MaxAccounts,
		Push:        d.m.cfg.Pusher != nil,
	})
	// What was already going on. A phone whose accounts were held has
	// registrations standing, and may have a call ringing on one of them.
	if len(accounts) > 0 {
		b.send(d.accountsMessage())
	}
	if lines := d.trace.backlog(); len(lines) > 0 {
		b.send(traceMsg{Type: "sip", Lines: lines})
	}
	if call != nil {
		b.send(call.message(d))
		// And whatever this page sends is a new stream of audio, numbered from
		// the start, whether it is the handset coming back to a call it was
		// already on or another one taking the telephone over.
		call.in.restart()
	}
	// A call held ringing while the handsets were woken is why this one came
	// back at all, so it is put in front of the page as soon as there is one.
	for _, a := range accounts {
		if a.ln.Load() != nil {
			a.ln.Load().resume()
		}
	}
}

// detach is the page closing. The registrations outlive it, for a while.
func (d *Device) detach(b *browser) {
	d.mu.Lock()
	if d.conn != b {
		d.mu.Unlock()
		return
	}
	d.conn = nil
	d.seen = time.Now()
	call := d.call
	empty := len(d.accounts) == 0
	d.mu.Unlock()

	// A call this browser was on ends with it. There is nothing left to carry
	// the audio, and a far end holding an open call hears silence.
	if call != nil {
		call.hangup("the browser closed")
	}
	if empty {
		d.m.drop(d)
		return
	}
	if !d.pushable() {
		d.log.Info("the browser closed, giving up its accounts")
		d.forget()
		d.m.drop(d)
		return
	}
	d.mu.Lock()
	d.park = time.AfterFunc(d.m.cfg.Park, func() { d.expire() })
	d.mu.Unlock()
	d.log.Info("the browser closed, holding its accounts", "for", d.m.cfg.Park)
}

// expire gives up a parked browser nobody came back to.
func (d *Device) expire() {
	d.mu.Lock()
	if d.conn != nil {
		d.mu.Unlock()
		return
	}
	d.park = nil
	d.mu.Unlock()
	d.log.Info("nobody came back for this phone, giving up its accounts")
	d.forget()
	d.m.drop(d)
}

// forget takes this browser off every account it was a member of, and takes
// down the ones nobody else is using.
func (d *Device) forget() {
	d.mu.Lock()
	accounts := d.accounts
	call := d.call
	d.accounts, d.config, d.call = nil, "", nil
	if d.park != nil {
		d.park.Stop()
		d.park = nil
	}
	d.mu.Unlock()

	if call != nil {
		call.hangup("the phone is going away")
	}
	for _, a := range accounts {
		if a.ln.Load() != nil {
			a.ln.Load().leave(d)
		}
	}
}

// ------------------------------------------------------------- the config --

// configure is the browser handing over its accounts, which it does on every
// visit and on every save.
//
// An account that has not changed keeps the registration it is already on,
// because a reconnect happens every time a phone changes network and a
// registration that comes and goes with it is a phone that rings for nobody in
// between. An account that is new joins the registration for its identity, or
// starts one if this is the first browser to ask for it.
// configure replaces what this browser has on it with what it just sent.
//
// It reports whether the telephone ended up with no accounts at all, not even
// a switched off one, which is the moment one can be got for it. Saying so
// here rather than acting on it keeps the decision with the caller: a browser
// arriving empty wants an account, and a registration being restored across a
// restart is a telephone that already had one.
func (d *Device) configure(text string) (empty bool) {
	parsed := baresip.ParseAll(text)
	over := 0
	if max := d.m.cfg.MaxAccounts; len(parsed) > max {
		over = len(parsed) - max
		parsed = parsed[:max]
	}

	d.mu.Lock()
	if text == d.config && len(d.accounts) == len(parsed) {
		// The browser has merely said hello again. Repeat where things stand.
		d.mu.Unlock()
		d.report()
		return len(parsed) == 0
	}
	// What this browser was on, by identity, so an unchanged account keeps its
	// registration rather than dropping and remaking it.
	held := map[string]*acct{}
	for _, a := range d.accounts {
		if a.ln.Load() != nil {
			held[a.ln.Load().key] = a
		}
	}
	var next []*acct
	for i, r := range parsed {
		a := &acct{
			id: itoa(i), num: r.Line, config: r.Config,
			parsed: r.Account, err: r.Err, enabled: r.Enabled,
		}
		if r.Err == nil && r.Enabled {
			if was, ok := held[r.Account.Identity()]; ok {
				a.ln.Store(was.ln.Load())
				delete(held, r.Account.Identity())
			}
		}
		next = append(next, a)
	}
	d.accounts, d.config = next, text
	d.mu.Unlock()

	// Anything this browser is no longer on. Done before the joins, so that
	// switching an account off and on again in one save does not leave the
	// registration briefly with nobody on it.
	for _, a := range held {
		d.trace.event(a.label(), "this phone is no longer on this account")
		a.ln.Load().leave(d)
	}
	for _, a := range next {
		switch {
		case a.err != nil:
			d.trace.event(a.label(), "this line could not be read: "+a.err.Error())
		case !a.enabled:
			d.trace.event(a.label(), "switched off on this phone")
		case a.ln.Load() == nil:
			a.ln.Store(d.m.join(d, a.parsed))
		}
	}
	if over > 0 {
		d.note("this phone takes " + itoa(d.m.cfg.MaxAccounts) + " accounts; the last " +
			itoa(over) + " were left out")
	}
	d.report()
	return len(parsed) == 0
}

// mint gets an account for a telephone that has none and hands it to the
// browser, which is the only place it will be kept: this server holds the
// accounts for as long as it is registering them and writes them nowhere else,
// so a minted one that never reaches local storage is a number nobody can ever
// use again.
//
// It runs on a goroutine of its own because the caller is the socket's read
// loop, and a telephone should not stop reading its own messages while an
// account server that may not be running is given five seconds to answer.
func (d *Device) mint(from string) {
	if d.m.cfg.Minter == nil {
		return
	}
	// One at a time per telephone. A browser that reconnects twice in quick
	// succession would otherwise be given two accounts and keep the second.
	if !d.minting.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer d.minting.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		line, err := d.m.cfg.Minter.Mint(ctx, "", from)
		if err != nil {
			d.log.Warn("could not get an account for a telephone that has none", "err", err)
			d.note("this telephone has no account, and one could not be got: " + err.Error())
			return
		}
		if !d.open() {
			// The page closed while the account server was answering. Saying
			// nothing is the honest outcome: there is nobody to hand it to,
			// and pretending otherwise would register a line whose password
			// exists in no browser anywhere.
			d.log.Warn("got an account for a telephone whose page had closed; it is being given up unused")
			return
		}
		// The browser is told before anything is registered, so that the one
		// copy of this that survives a reload is written down first.
		d.send(configMsg{Type: "config", Text: line,
			Note: "this telephone had no account, so it was given one"})
		d.configure(line)
	}()
}

// ------------------------------------------------------- across a restart --

// Saved is one browser as it survives a restart. The accounts are the text it
// last handed over, which is everything needed to put the registrations back.
type Saved struct {
	ID       string
	Accounts string
	Seen     time.Time
}

// Export is every browser worth writing down. One with no accounts is not:
// there would be nothing to bring back.
func (m *Manager) Export() []Saved {
	m.mu.Lock()
	devices := make([]*Device, 0, len(m.devices))
	for _, d := range m.devices {
		devices = append(devices, d)
	}
	m.mu.Unlock()

	out := make([]Saved, 0, len(devices))
	for _, d := range devices {
		d.mu.Lock()
		config, seen := d.config, d.seen
		if d.conn != nil {
			// It is open right now, so now is when it was last seen.
			seen = time.Now()
		}
		d.mu.Unlock()
		if strings.TrimSpace(config) == "" {
			continue
		}
		out = append(out, Saved{ID: d.id, Accounts: config, Seen: seen})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Restore brings a browser's accounts back after a restart, in the state they
// would have been in had the process never stopped: registered, with no page
// attached, and counting down the rest of Park.
//
// It reports false for a phone not worth bringing back, which is one that has
// been gone longer than Park would have held it. A restart is not a reason to
// give a telephone more time than it had.
func (m *Manager) Restore(s Saved) bool {
	if strings.TrimSpace(s.Accounts) == "" {
		return false
	}
	left := m.cfg.Park - time.Since(s.Seen)
	if m.cfg.Park <= 0 || left <= 0 {
		return false
	}

	m.mu.Lock()
	if m.devices[s.ID] != nil {
		m.mu.Unlock()
		return false
	}
	if m.cfg.MaxPhones > 0 && len(m.devices) >= m.cfg.MaxPhones {
		m.mu.Unlock()
		return false
	}
	d := newDevice(m, s.ID)
	d.seen = s.Seen
	m.devices[s.ID] = d
	m.mu.Unlock()

	// The same path a browser takes, which is what makes this a restore and
	// not a second way of starting a registration.
	d.configure(s.Accounts)

	d.mu.Lock()
	d.park = time.AfterFunc(left, func() { d.expire() })
	d.mu.Unlock()
	d.log.Info("brought this phone back", "for", left.Round(time.Second))
	return true
}

// join puts a browser on the registration for an account, starting one if this
// is the first browser to ask for it. It returns nil once the server is shutting
// down.
func (m *Manager) join(d *Device, acct baresip.Account) *line {
	key := acct.Identity()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	l := m.lines[key]
	fresh := l == nil
	if fresh {
		l = newLine(m, key, acct)
		m.lines[key] = l
	}
	m.mu.Unlock()

	l.add(d)
	if fresh {
		l.start()
	} else {
		d.trace.event(acct.Label(), "joined a registration this server already holds")
		l.report()
	}
	return l
}

// release drops a registration nobody is on any more.
func (m *Manager) release(l *line) {
	m.mu.Lock()
	if m.lines[l.key] == l {
		delete(m.lines, l.key)
	}
	m.mu.Unlock()
	go l.stop()
}

// accountsMessage is the whole list, which is what the page renders from.
func (d *Device) accountsMessage() accountsMsg {
	d.mu.Lock()
	accounts := append([]*acct(nil), d.accounts...)
	d.mu.Unlock()
	list := make([]AccountInfo, 0, len(accounts))
	for _, a := range accounts {
		list = append(list, a.info())
	}
	return accountsMsg{Type: "accounts", List: list}
}

// report tells the page where every account stands.
func (d *Device) report() { d.send(d.accountsMessage()) }

// note puts a sentence on the page.
func (d *Device) note(text string) { d.send(noteMsg{Type: "note", Text: text}) }

// send hands a control message to the page, if there is one.
func (d *Device) send(v any) {
	d.mu.Lock()
	b := d.conn
	d.mu.Unlock()
	if b != nil {
		b.send(v)
	}
}

// sendAudio hands a packet to the page.
func (d *Device) sendAudio(data []byte) {
	d.mu.Lock()
	b := d.conn
	d.mu.Unlock()
	if b != nil {
		b.sendAudio(data)
	}
}

// open reports whether there is a page on the other end.
func (d *Device) open() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.conn != nil
}

// free reports whether this browser could take a call: there is a page on the
// other end of it and it is not already on one.
func (d *Device) free() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.conn != nil && d.call == nil
}

// account finds one by the id the page was given.
func (d *Device) account(id string) *acct {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, a := range d.accounts {
		if a.id == id && a.ln.Load() != nil {
			return a
		}
	}
	// A page that has not been told the list yet, or an id that has gone: the
	// first account that can place a call is a better answer than none.
	for _, a := range d.accounts {
		if a.ln.Load() != nil {
			return a
		}
	}
	return nil
}

// acctFor finds this browser's handle on a registration.
func (d *Device) acctFor(l *line) *acct {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, a := range d.accounts {
		if a.ln.Load() == l {
			return a
		}
	}
	return nil
}

// ------------------------------------------------------------ stats -------

// AccountStats is one account in the stats endpoint.
type AccountStats struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	State   string `json:"state"`
	Shared  int    `json:"shared,omitempty"`
}

// PhoneStats is one browser's phone, as /api/stats reports it.
type PhoneStats struct {
	ID        string         `json:"id"`
	Open      bool           `json:"open"`
	Accounts  []AccountStats `json:"accounts"`
	Call      string         `json:"call,omitempty"`
	Codec     string         `json:"codec,omitempty"`
	Muted     bool           `json:"muted,omitempty"`
	TxPackets uint64         `json:"txPackets"`
	RxPackets uint64         `json:"rxPackets"`
	Invalid   uint64         `json:"invalid,omitempty"`
	Dropped   uint64         `json:"dropped,omitempty"`
}

// Snapshot reports every phone this server is holding.
func (m *Manager) Snapshot() []PhoneStats {
	m.mu.Lock()
	devices := make([]*Device, 0, len(m.devices))
	for _, d := range m.devices {
		devices = append(devices, d)
	}
	m.mu.Unlock()

	out := make([]PhoneStats, 0, len(devices))
	for _, d := range devices {
		out = append(out, d.stats())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (d *Device) stats() PhoneStats {
	d.mu.Lock()
	b, accounts, call := d.conn, append([]*acct(nil), d.accounts...), d.call
	d.mu.Unlock()

	s := PhoneStats{ID: short(d.id), Open: b != nil}
	for _, a := range accounts {
		info := a.info()
		s.Accounts = append(s.Accounts, AccountStats{
			Name: info.Name, Address: info.Address, State: info.State, Shared: info.Shared,
		})
	}
	if call != nil {
		s.Call, s.Codec = call.describe()
	}
	if b != nil {
		s.Muted = b.muted.Load()
		s.TxPackets = b.txPackets.Load()
		s.RxPackets = b.rxPackets.Load()
		s.Invalid = b.invalid.Load()
		s.Dropped = b.dropped.Load()
	}
	return s
}

// itoa keeps the account ids short without dragging strconv through every
// file that builds one.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [8]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// codecsOf turns an account's audio_codecs preference into the order this
// server offers them in. An empty preference offers everything.
func codecsOf(a baresip.Account) []string {
	if len(a.Codecs) == 0 {
		return []string{audio.CodecOpus, audio.CodecPCMA, audio.CodecPCMU}
	}
	return a.Codecs
}

// serverOf is the address an account actually talks to, for the screen.
func serverOf(a baresip.Account) string {
	return a.Host + ":" + itoa(a.Port) + " " + strings.ToUpper(a.Transport)
}
