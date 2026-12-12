package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/accounts"
	"github.com/mevdschee/websip-server/internal/switchboard"
	"github.com/mevdschee/websip-server/internal/switchboard/sdp"
	"github.com/mevdschee/websip-server/internal/switchboard/sip"
	"github.com/mevdschee/websip-server/internal/users"
)

// sweepEvery is how often expired registrations and calls that have not been
// heard about are swept up.
const sweepEvery = 30 * time.Second

// exchangeConfig is how our own switchboard is set up.
type exchangeConfig struct {
	domain      string
	addr        string
	maxAccounts int
	mintRate    int
	opus        sdp.Options
	// saved is the switchboard's part of the state file, empty on a first run.
	saved json.RawMessage
	// save writes the state file, for an account that is about to be given out.
	save func() error
}

// exchange is our own switchboard with everything it needs around it. The
// telephones in this process reach it over SIP on the loopback, exactly as
// they would reach anybody else's, and know nothing else about it.
type exchange struct {
	minter *accounts.Minter
	users  *users.Store
	board  *switchboard.Switchboard
	tp     *sip.Transport
	log    *slog.Logger

	quit chan struct{}
	done sync.WaitGroup
}

// kept is the switchboard's part of the state file.
type kept struct {
	Users         []*users.User              `json:"users"`
	Registrations []switchboard.SavedBinding `json:"registrations,omitempty"`
}

func startExchange(cfg exchangeConfig, log *slog.Logger) (*exchange, error) {
	if cfg.domain == "" {
		return nil, errors.New("-domain is what accounts are named in and cannot be empty")
	}
	if cfg.opus.Bitrate < 6000 {
		return nil, fmt.Errorf("-opus-bitrate is %d; Opus does not encode below 6000", cfg.opus.Bitrate)
	}
	store := users.New(cfg.domain, cfg.maxAccounts, log)
	board := switchboard.New(switchboard.Config{
		Domain: cfg.domain, Users: store, Opus: cfg.opus, Log: log,
	})

	was, err := readKept(cfg.saved)
	if err != nil {
		return nil, err
	}
	store.Restore(was.Users)
	back := board.Registrar().Restore(was.Registrations, time.Now())

	// The registrations are back before the socket is open, so no call can
	// arrive for somebody the file remembers and the registrar does not.
	tp, err := sip.Listen(cfg.addr, "", log, board.Handle)
	if err != nil {
		return nil, err
	}
	board.Attach(tp)
	advert := tp.Advertise()
	log.Info("the switchboard is answering", "on", advert.HostPort(), "domain", cfg.domain,
		"accounts", store.Count(), "registrations", back)

	x := &exchange{
		users: store, board: board, tp: tp, log: log, quit: make(chan struct{}),
		minter: accounts.New(store, accounts.Config{
			Domain:    cfg.domain,
			Transport: "udp",
			// The domain says who an account is, and need not resolve to this
			// machine. The proxy in the line is where the switchboard is.
			Outbound:  "sip:" + net.JoinHostPort(advert.Host, strconv.Itoa(advert.Port)),
			PerMinute: cfg.mintRate,
			Save:      cfg.save,
			Log:       log,
		}),
	}
	x.done.Add(1)
	go x.sweep()
	return x, nil
}

func (x *exchange) sweep() {
	defer x.done.Done()
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			x.board.Sweep()
		case <-x.quit:
			return
		}
	}
}

// stop stops answering.
func (x *exchange) stop() {
	close(x.quit)
	x.done.Wait()
	x.tp.Close()
	x.log.Info("the switchboard has stopped", "accounts", x.users.Count(),
		"registrations", x.board.Registrar().Count())
}

// stats is how busy the switchboard is. These are counts and nothing else,
// because /api/stats is public: which numbers exist and who is talking to whom
// is nobody's business.
func (x *exchange) stats() map[string]int {
	return map[string]int{
		"accounts":      x.users.Count(),
		"registrations": x.board.Registrar().Count(),
		"calls":         len(x.board.Calls().All()),
	}
}

// snapshot is the switchboard's part of the state file.
func (x *exchange) snapshot() (json.RawMessage, error) {
	return json.Marshal(kept{
		Users:         x.users.Snapshot(),
		Registrations: x.board.Registrar().Snapshot(),
	})
}

// readKept reads the switchboard's part of the state file. Anything doubtful is
// an error rather than a shorter list, because starting without somebody's
// account and then writing that down is how it is lost.
func readKept(raw json.RawMessage) (kept, error) {
	var was kept
	if len(raw) == 0 {
		return was, nil
	}
	if err := json.Unmarshal(raw, &was); err != nil {
		return kept{}, fmt.Errorf("the accounts in the state file are not readable: %w", err)
	}
	seen := map[string]bool{}
	for _, u := range was.Users {
		switch {
		case u == nil || !users.ValidExtension(u.Extension) || u.Password == "":
			return kept{}, errors.New("one of the accounts in the state file is not a usable one")
		case seen[u.Extension]:
			return kept{}, fmt.Errorf("%s is in the state file twice", u.Extension)
		}
		seen[u.Extension] = true
	}
	return was, nil
}
