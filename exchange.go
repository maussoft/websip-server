package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/accounts"
	"github.com/mevdschee/websip-server/internal/switchboard"
	"github.com/mevdschee/websip-server/internal/switchboard/sdp"
	"github.com/mevdschee/websip-server/internal/switchboard/sip"
	"github.com/mevdschee/websip-server/internal/switchboard/state"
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
	path        string // the accounts and registrations, encrypted
	keyPath     string
}

// exchange is our own switchboard with everything it needs around it. The
// telephones in this process reach it over SIP on the loopback, exactly as
// they would reach anybody else's, and know nothing else about it.
type exchange struct {
	minter *accounts.Local
	users  *users.Store
	board  *switchboard.Switchboard
	tp     *sip.Transport
	keeper *state.Keeper
	log    *slog.Logger

	quit chan struct{}
	done sync.WaitGroup
}

// kept is what the switchboard writes down. It is the shape websip-accounts
// gave its state file.
type kept struct {
	Version       int                        `json:"version"`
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

	key, _, err := state.LoadKey(cfg.keyPath)
	if err != nil {
		return nil, err
	}
	file, err := state.Open(cfg.path, key, log)
	if err != nil {
		return nil, err
	}
	var saved kept
	if _, err := file.Load(&saved); err != nil {
		log.Error("could not read the switchboard's accounts; carrying on with none", "err", err)
	}
	store.Restore(saved.Users)
	back := board.Registrar().Restore(saved.Registrations, time.Now())

	// The registrations are back before the socket is open, so no call can
	// arrive for somebody the file remembers and the registrar does not.
	tp, err := sip.Listen(cfg.addr, "", log, board.Handle)
	if err != nil {
		return nil, err
	}
	board.Attach(tp)
	advert := tp.Advertise()
	log.Info("the switchboard is answering", "on", advert.HostPort(), "domain", cfg.domain,
		"accounts", store.Count(), "registrations", back, "state", cfg.path)

	reg := board.Registrar()
	x := &exchange{
		users: store, board: board, tp: tp, log: log, quit: make(chan struct{}),
		minter: accounts.NewLocal(store, accounts.LocalConfig{
			Domain:    cfg.domain,
			Transport: "udp",
			// The domain says who an account is, and need not resolve to this
			// machine. The proxy in the line is where the switchboard is.
			Outbound:  "sip:" + net.JoinHostPort(advert.Host, strconv.Itoa(advert.Port)),
			PerMinute: cfg.mintRate,
			Log:       log,
		}),
		keeper: state.NewKeeper(file,
			func() any {
				return kept{Version: 1, Users: store.Snapshot(), Registrations: reg.Snapshot()}
			},
			func() bool { return store.Dirty() || reg.Dirty() },
			func() { store.Clean(); reg.Clean() },
			state.Every, log),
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

// stop writes everything down and stops answering.
func (x *exchange) stop() {
	close(x.quit)
	x.done.Wait()
	x.tp.Close()
	x.keeper.Stop()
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

// defaultSwitchboardPath is where the switchboard's accounts are kept, beside
// the rest of the state and under the same key.
func defaultSwitchboardPath() string {
	return filepath.Join(stateDir(), "switchboard.json")
}
