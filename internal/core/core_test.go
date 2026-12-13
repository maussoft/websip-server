package core

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	laptop = "aaaaaaaaaaaaaaaa"
	mobile = "bbbbbbbbbbbbbbbb"
)

// client is the far end of a connection.
type client struct {
	t      *testing.T
	in     chan []byte // what it says
	speak  chan []byte // and in audio
	out    chan []byte // what it is told
	hear   chan []byte // and in audio
	gone   chan struct{}
	once   sync.Once
	nextID int
}

func (c *client) Read() (bool, []byte, error) {
	select {
	case b := <-c.in:
		return false, b, nil
	case b := <-c.speak:
		return true, b, nil
	case <-c.gone:
		return false, nil, io.EOF
	}
}
func (c *client) Write(binary bool, b []byte) error {
	if binary {
		c.hear <- b
	} else {
		c.out <- b
	}
	return nil
}
func (c *client) Ping() error  { return nil }
func (c *client) Close(string) { c.once.Do(func() { close(c.gone) }) }

// next is the next thing the client is told.
func (c *client) next() map[string]any {
	c.t.Helper()
	select {
	case b := <-c.out:
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			c.t.Fatal(err)
		}
		return m
	case <-time.After(5 * time.Second):
		c.t.Fatal("heard nothing")
		return nil
	}
}

// ask makes a request and returns its answer.
func (c *client) ask(m map[string]any) map[string]any {
	c.t.Helper()
	c.nextID++
	m["id"] = c.nextID
	b, _ := json.Marshal(m)
	c.in <- b
	got := c.next()
	if got["re"] != float64(c.nextID) {
		c.t.Fatalf("asked %v and heard %v", m, got)
	}
	return got
}

func (c *client) ok(m map[string]any) map[string]any {
	c.t.Helper()
	got := c.ask(m)
	if got["type"] != "ok" {
		c.t.Fatalf("%v got %v", m["type"], got)
	}
	return got
}

func (c *client) refused(code string, m map[string]any) {
	c.t.Helper()
	if got := c.ask(m); got["type"] != "error" || got["code"] != code || got["text"] == "" {
		c.t.Errorf("%v got %v, want the error %q", m["type"], got, code)
	}
}

func (c *client) ended() {
	c.t.Helper()
	select {
	case <-c.gone:
	case <-time.After(5 * time.Second):
		c.t.Fatal("the connection is still open")
	}
}

type bench struct {
	*Hub
	t *testing.T
	// broken makes saving fail.
	broken atomic.Bool
	saves  atomic.Int32
	post   *postbox
}

// postbox is everybody's mailbox.
type postbox struct {
	mu   sync.Mutex
	last map[string]string // the latest code, by address
	told map[string]string // the number that no longer has it, by address
	sent int
	err  error
}

func (p *postbox) SendCode(to, code string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.last[to] = code
	p.sent++
	return nil
}

func (p *postbox) SendChanged(to, number string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.told[to] = number
	return nil
}

func (p *postbox) code(address string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last[address]
}
func (p *postbox) fail(err error) { p.mu.Lock(); defer p.mu.Unlock(); p.err = err }

func newBench(t *testing.T, tune func(*Config)) *bench {
	b := &bench{t: t, post: &postbox{last: map[string]string{}, told: map[string]string{}}}
	cfg := Config{
		Accounts: NewAccounts(0, func() error {
			if b.broken.Load() {
				return errors.New("disk full at /var/lib/secret")
			}
			b.saves.Add(1)
			return nil
		}),
		Mailer:          b.post,
		CreatePerMinute: 100, FailuresPerMinute: 100, CodesPerNetwork: 100,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if tune != nil {
		tune(&cfg)
	}
	b.Hub = NewHub(cfg)
	return b
}

func (b *bench) connectFrom(from string) *client {
	b.t.Helper()
	c := &client{t: b.t, in: make(chan []byte), speak: make(chan []byte),
		out: make(chan []byte, 64), hear: make(chan []byte, 64), gone: make(chan struct{})}
	go b.Serve(c, from)
	b.t.Cleanup(func() { c.Close("") })
	if got := c.next(); got["type"] != "hello" || got["version"] != float64(Version) {
		b.t.Fatalf("greeted with %v", got)
	}
	return c
}

func (b *bench) connect() *client { b.t.Helper(); return b.connectFrom("192.0.2.1") }

func (b *bench) newcomer(device string) (c *client, number, key string) {
	b.t.Helper()
	c = b.connect()
	got := c.ok(b.coded(c, device+"@example.com", device))
	return c, got["number"].(string), got["key"].(string)
}

// coded asks for a code and returns the message that confirms it.
func (b *bench) coded(c *client, email, device string) map[string]any {
	b.t.Helper()
	c.ok(map[string]any{"type": "email", "email": email, "device": device})
	return confirm(email, b.post.code(strings.ToLower(strings.TrimSpace(email))), device)
}

func confirm(email, code, device string) map[string]any {
	return map[string]any{"type": "confirm", "email": email, "code": code, "device": device}
}

func login(number, key, device string) map[string]any {
	return map[string]any{"type": "login", "number": number, "key": key, "device": device}
}

func TestANewcomerIsGivenANumberAndCanComeBack(t *testing.T) {
	b := newBench(t, nil)
	c, number, key := b.newcomer(laptop)
	if !validNumber(number) || len(key) < 24 {
		t.Fatalf("given %q and %q", number, key)
	}
	if !b.Online(number) {
		t.Error("creating an account did not log in")
	}
	c.ok(map[string]any{"type": "name", "name": " Front desk "})
	c.ok(map[string]any{"type": "block", "number": "100789"})
	c.Close("")
	for i := 0; b.Online(number); i++ {
		if i > 500 {
			t.Fatal("still online after hanging up")
		}
		time.Sleep(time.Millisecond)
	}

	got := b.connect().ok(login(number, key, laptop))
	blocked, _ := got["blocked"].([]any)
	if got["name"] != "Front desk" || len(blocked) != 1 || blocked[0] != "100789" {
		t.Errorf("came back to %v", got)
	}
}

func TestTheKeyIsNotKept(t *testing.T) {
	b := newBench(t, nil)
	_, _, key := b.newcomer(laptop)
	saved, _ := json.Marshal(b.accounts.Snapshot())
	if strings.Contains(string(saved), key) {
		t.Error("the key is in the state")
	}
}

func TestAWrongKeyAndAnUnknownNumberGetTheSameAnswer(t *testing.T) {
	b := newBench(t, nil)
	_, number, _ := b.newcomer(laptop)
	unknown := "100000"
	if number == unknown {
		unknown = "100001"
	}
	c := b.connect()
	wrong := c.ask(login(number, "guess", laptop))
	nobody := c.ask(login(unknown, "guess", laptop))
	delete(wrong, "re")
	delete(nobody, "re")
	w, _ := json.Marshal(wrong)
	n, _ := json.Marshal(nobody)
	if string(w) != string(n) || wrong["code"] != "login" {
		t.Errorf("a wrong key gets %s, an unknown number %s", w, n)
	}
}

func TestWrongKeysAreLimitedPerAddressAndNotPerNumber(t *testing.T) {
	b := newBench(t, func(c *Config) { c.FailuresPerMinute = 3 })
	owner, number, key := b.newcomer(laptop)
	thief := b.connectFrom("198.51.100.7")
	for i := 0; i < 3; i++ {
		thief.refused("login", login(number, "guess", mobile))
	}
	thief.refused("limit", login(number, "guess", mobile))

	// The owner is not locked out by it, however often they log in.
	owner.Close("")
	for i := 0; i < 10; i++ {
		b.connect().ok(login(number, key, laptop))
	}
}

func TestNothingIsPossibleBeforeLoggingInAndNoSecondLoginAfter(t *testing.T) {
	b := newBench(t, nil)
	c := b.connect()
	for _, typ := range []string{"name", "block", "delete", "nonsense", ""} {
		c.refused("invalid", map[string]any{"type": typ, "number": "100789"})
	}
	c.refused("invalid", map[string]any{"type": "email", "email": "a@example.com", "device": "short"})
	again := b.coded(c, "a@example.com", laptop)
	c.ok(again)
	c.refused("invalid", login("482913", "key", laptop))
	c.refused("invalid", map[string]any{"type": "nonsense"})

	c.in <- []byte("{not json")
	if got := c.next(); got["code"] != "invalid" {
		t.Errorf("nonsense got %v", got)
	}
}

func TestAConnectionThatNeverLogsInIsClosed(t *testing.T) {
	b := newBench(t, func(c *Config) { c.LoginWithin = 100 * time.Millisecond })
	in := b.connect()
	in.ok(b.coded(in, "a@example.com", laptop))
	waiting := b.connect()
	code := b.coded(waiting, "b@example.com", mobile)
	b.connect().ended()
	time.Sleep(100 * time.Millisecond)
	waiting.ok(code) // somebody looking for their mail is given the time
	in.ok(map[string]any{"type": "name", "name": "still here"})
}

func TestTheSameDeviceComingBackReplacesItself(t *testing.T) {
	b := newBench(t, nil)
	old, number, key := b.newcomer(laptop)
	c := b.connect()
	c.ok(login(number, key, laptop))
	old.ended()
	select {
	case m := <-old.out:
		t.Errorf("the old connection was told %s", m)
	default:
	}
	time.Sleep(20 * time.Millisecond) // for the old one to have left
	if !b.Online(number) {
		t.Error("the old connection took the new one with it")
	}
	c.ok(map[string]any{"type": "name", "name": "x"})
}

func TestAnAccountOnlyMovesWhenAsked(t *testing.T) {
	b := newBench(t, nil)
	old, number, key := b.newcomer(laptop)
	c := b.connect()
	c.refused("elsewhere", login(number, key, mobile))
	old.ok(map[string]any{"type": "name", "name": "undisturbed"})

	move := login(number, key, mobile)
	move["move"] = true
	if got := c.ok(move); got["name"] != "undisturbed" {
		t.Errorf("moved to %v", got)
	}
	if got := old.next(); got["type"] != "moved" {
		t.Errorf("the old device was told %v", got)
	}
	old.ended()

	// Coming back by itself does not take the account back, also not once
	// nobody is connected.
	c.Close("")
	b.connect().refused("elsewhere", login(number, key, laptop))
}

func TestWhereAnAccountIsSurvivesARestart(t *testing.T) {
	b := newBench(t, nil)
	_, number, key := b.newcomer(laptop)
	raw, _ := json.Marshal(b.accounts.Snapshot())

	next := newBench(t, nil)
	var saved []Account
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if err := next.accounts.Restore(saved); err != nil {
		t.Fatal(err)
	}
	next.connect().refused("elsewhere", login(number, key, mobile))
	next.connect().ok(login(number, key, laptop))
}

func TestDeletingTakesTheKeyAndLeavesNothing(t *testing.T) {
	b := newBench(t, nil)
	c, number, key := b.newcomer(laptop)
	c.refused("login", map[string]any{"type": "delete", "key": "guess"})
	c.ok(map[string]any{"type": "delete", "key": key})
	c.ended()
	if b.accounts.Count() != 0 || b.Online(number) {
		t.Error("something is left")
	}
	b.connect().refused("login", login(number, key, laptop))
}

func TestBlocking(t *testing.T) {
	b := newBench(t, nil)
	c, number, _ := b.newcomer(laptop)
	block := func(typ, other string) map[string]any {
		return map[string]any{"type": typ, "number": other}
	}
	c.ok(block("block", "100789"))
	c.ok(block("block", "100789"))
	if a, _ := b.accounts.Get(number); len(a.Blocked) != 1 {
		t.Errorf("the list is %v", a.Blocked)
	}
	if !b.accounts.HasBlocked(number, "100789") || b.accounts.HasBlocked("100789", number) {
		t.Error("blocked the wrong way round")
	}
	c.refused("invalid", block("block", number))
	c.refused("invalid", block("block", "+31201234567"))
	c.ok(block("unblock", "100789"))
	if b.accounts.HasBlocked(number, "100789") {
		t.Error("still blocked")
	}
}

// What could not be written down did not happen, and the reason stays here.
func TestAChangeThatCannotBeSavedIsUndone(t *testing.T) {
	b := newBench(t, nil)
	c, number, key := b.newcomer(laptop)
	c.ok(map[string]any{"type": "name", "name": "before"})
	b.broken.Store(true)

	c.refused("failed", map[string]any{"type": "name", "name": "after"})
	c.refused("failed", map[string]any{"type": "block", "number": "100789"})
	c.refused("failed", map[string]any{"type": "delete", "key": key})
	other := b.connect()
	move := login(number, key, mobile)
	move["move"] = true
	other.refused("failed", move)
	newcomer := b.coded(other, "new@example.com", mobile)
	got := other.ask(newcomer)
	if got["code"] != "failed" || strings.Contains(got["text"].(string), "secret") {
		t.Errorf("told %v", got)
	}

	a, ok := b.accounts.Get(number)
	if !ok || a.Name != "before" || a.Device != laptop || len(a.Blocked) != 0 || b.accounts.Count() != 1 {
		t.Errorf("left with %+v", a)
	}
	b.broken.Store(false)
	c.ok(map[string]any{"type": "name", "name": "after"})
	other.ok(newcomer) // the code was not used up by it
}

func TestCreatingIsLimited(t *testing.T) {
	b := newBench(t, func(c *Config) { c.CreatePerMinute = 2; c.Accounts = NewAccounts(3, nil) })
	join := func(from, who string) (*client, map[string]any) {
		c := b.connectFrom(from)
		return c, b.coded(c, who+"@example.com", laptop)
	}
	const here, there = "192.0.2.1", "198.51.100.7"
	for _, who := range []string{"a", "b"} {
		c, m := join(here, who)
		c.ok(m)
	}
	c, m := join(here, "c")
	c.refused("limit", m)
	// Getting a number back is not making one.
	c, m = join(here, "a")
	c.ok(m)
	c, m = join(there, "d")
	c.ok(m)
	c, m = join(there, "e")
	c.refused("full", m)
}

func TestNames(t *testing.T) {
	for name, ok := range map[string]bool{
		"": true, "Zoë 🙂": true, strings.Repeat("é", 64): true,
		strings.Repeat("é", 65): false, "two\nlines": false, "turned‮round": false,
	} {
		if _, got := cleanName(name); got != ok {
			t.Errorf("%q allowed: %v", name, got)
		}
	}
}

func TestADoubtfulStateIsRefused(t *testing.T) {
	good := Account{Number: "100123", Email: "a@example.com", KeyHash: hashKey("x"), Device: laptop}
	bad := func(change func(*Account)) []Account { a := good; change(&a); return []Account{a} }
	for name, list := range map[string][]Account{
		"twice":     {good, good},
		"one email": {good, func() Account { a := good; a.Number = "100124"; return a }()},
		"no email":  bad(func(a *Account) { a.Email = "" }),
		"number":    bad(func(a *Account) { a.Number = "12" }),
		"no hash":   bad(func(a *Account) { a.KeyHash = "" }),
		"half hash": bad(func(a *Account) { a.KeyHash = a.KeyHash[:32] }),
	} {
		if err := NewAccounts(0, nil).Restore(list); err == nil {
			t.Errorf("%s: it was accepted", name)
		}
	}
	if err := NewAccounts(0, nil).Restore([]Account{good}); err != nil {
		t.Error(err)
	}
}

// Many devices wanting one account at once: one gets it, and the account and
// the connection agree on which.
func TestManyMovesAtOnceEndInOnePlace(t *testing.T) {
	b := newBench(t, nil)
	_, number, key := b.newcomer(laptop)
	var wg sync.WaitGroup
	devices := sync.Map{}
	for i := 0; i < 16; i++ {
		device := strings.Repeat(string("0123456789abcdef"[i]), 20)
		c := b.connect()
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, _ := json.Marshal(map[string]any{"type": "login", "id": 1, "number": number,
				"key": key, "device": device, "move": true})
			c.in <- m
			<-c.out
			devices.Store(device, c)
		}()
	}
	wg.Wait()
	a, _ := b.accounts.Get(number)
	winner, ok := devices.Load(a.Device)
	if !ok || b.session(number) == nil || b.session(number).conn != Conn(winner.(*client)) {
		t.Errorf("the account is on %s and the connection is another's", a.Device)
	}
}
