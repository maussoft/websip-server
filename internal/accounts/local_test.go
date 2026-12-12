package accounts

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/mevdschee/websip-server/internal/users"
)

func local(max, perMinute int) (*Local, *users.Store) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := users.New("phones.test", max, log)
	return NewLocal(store, LocalConfig{
		Domain: "phones.test", Transport: "udp", Outbound: "sip:127.0.0.1:5060",
		PerMinute: perMinute, Log: log,
	}), store
}

func TestALocalAccountLineIsUsableAsItStands(t *testing.T) {
	l, store := local(0, 10)
	got, err := l.Mint(context.Background(), "Front desk", "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	u := store.Snapshot()[0]
	want := `"Front desk" <sip:` + u.Extension + ":" + u.Password +
		`@phones.test>;regint=300;outbound="sip:127.0.0.1:5060";audio_codecs=opus`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

func TestOneAddressCannotUseUpEverybodysLimit(t *testing.T) {
	l, store := local(0, 2)
	ask := func(from string) error {
		_, err := l.Mint(context.Background(), "", from)
		return err
	}
	for i := 0; i < 2; i++ {
		if err := ask("192.0.2.1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := ask("192.0.2.1"); !errors.Is(err, ErrTooFast) {
		t.Errorf("the third ask got %v, want %v", err, ErrTooFast)
	}
	if err := ask("192.0.2.2"); err != nil {
		t.Errorf("somebody else was refused: %v", err)
	}
	if store.Count() != 3 {
		t.Errorf("%d accounts, want 3", store.Count())
	}
}

func TestAnIPv6NetworkIsCountedAsOneAddress(t *testing.T) {
	for _, c := range []struct {
		a, b string
		same bool
	}{
		{"2001:db8:1:2::1", "2001:db8:1:2:ffff::9", true},
		{"2001:db8:1:2::1", "2001:db8:1:3::1", false},
		{"::ffff:192.0.2.1", "192.0.2.1", true},
		{"192.0.2.1", "192.0.2.2", false},
	} {
		if got := limitKey(c.a) == limitKey(c.b); got != c.same {
			t.Errorf("%s and %s counted as the same: %v", c.a, c.b, got)
		}
	}
}

func TestAFullSwitchboardSaysSo(t *testing.T) {
	l, _ := local(1, 10)
	if _, err := l.Mint(context.Background(), "", "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	_, err := l.Mint(context.Background(), "", "192.0.2.1")
	if err == nil || !strings.Contains(err.Error(), "room") {
		t.Errorf("got %v", err)
	}
}
