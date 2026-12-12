package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mevdschee/websip-server/internal/accounts"
	"github.com/mevdschee/websip-server/internal/baresip"
	"github.com/mevdschee/websip-server/internal/state"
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
	// saved is the state file as it was found, and importFrom the directory of
	// a websip-accounts server to take over, if there is one.
	saved      state.Contents
	importFrom string
	// save writes the state file, for an account that is about to be given out.
	save func() error
}

// exchange is our own switchboard with everything it needs around it. The
// telephones in this process reach it over SIP on the loopback, exactly as
// they would reach anybody else's, and know nothing else about it.
type exchange struct {
	minter *accounts.Local
	users  *users.Store
	board  *switchboard.Switchboard
	tp     *sip.Transport
	// imported is whether a websip-accounts server was taken over, now or in
	// an earlier run.
	imported bool
	log      *slog.Logger

	quit chan struct{}
	done sync.WaitGroup
}

// kept is the switchboard's part of the state file.
type kept struct {
	// Imported is set once the accounts of a websip-accounts server have been
	// taken over. It stops a flag left in a unit file from bringing back, at
	// every start, accounts that have been deleted since.
	Imported      bool                       `json:"imported,omitempty"`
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

	was, err := accountsFrom(cfg, log)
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
		minter: accounts.NewLocal(store, accounts.LocalConfig{
			Domain:    cfg.domain,
			Transport: "udp",
			// The domain says who an account is, and need not resolve to this
			// machine. The proxy in the line is where the switchboard is.
			Outbound:  "sip:" + net.JoinHostPort(advert.Host, strconv.Itoa(advert.Port)),
			PerMinute: cfg.mintRate,
			Save:      cfg.save,
			Log:       log,
		}),
		imported: was.Imported,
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
		Imported:      x.imported,
		Users:         x.users.Snapshot(),
		Registrations: x.board.Registrar().Snapshot(),
	})
}

// accountsFrom works out which accounts the switchboard starts with. Anything
// doubtful is an error rather than a shorter list, because starting without
// somebody's account and then writing that down is how it is lost.
func accountsFrom(cfg exchangeConfig, log *slog.Logger) (kept, error) {
	var was kept
	if len(cfg.saved.Switchboard) > 0 {
		if err := json.Unmarshal(cfg.saved.Switchboard, &was); err != nil {
			return kept{}, fmt.Errorf("the accounts in the state file are not readable: %w", err)
		}
		if err := checkUsers(was.Users); err != nil {
			return kept{}, fmt.Errorf("the accounts in the state file: %w", err)
		}
	}
	switch {
	case cfg.importFrom != "" && was.Imported:
		log.Info("the websip-accounts server was already taken over, so -import-accounts can go")
	case cfg.importFrom != "":
		if err := takeOver(&was, cfg.importFrom); err != nil {
			return kept{}, fmt.Errorf("taking over the accounts in %s: %w", cfg.importFrom, err)
		}
		log.Info("took over the accounts of a websip-accounts server",
			"from", cfg.importFrom, "accounts", len(was.Users))
	case len(cfg.saved.Switchboard) == 0:
		// The first run with a switchboard of our own. If the phones already
		// have numbers on this domain then somebody else handed those out.
		if n := strangers(cfg); n > 0 {
			return kept{}, fmt.Errorf("%d saved accounts are on %s already and this switchboard "+
				"has no record of them: take over the server that handed them out with "+
				"-import-accounts, or go on using it with -mint", n, cfg.domain)
		}
	}
	return was, nil
}

// takeOver adds the accounts of a websip-accounts server to was. Its
// registrations are left behind: they were for telephones in the process this
// one replaces, and those register again by themselves.
func takeOver(was *kept, dir string) error {
	plain, err := state.ReadAccountsServer(dir)
	if err != nil {
		return err
	}
	var old struct {
		Version int           `json:"version"`
		Users   []*users.User `json:"users"`
	}
	if err := json.Unmarshal(plain, &old); err != nil {
		return err
	}
	if old.Version != 1 {
		return fmt.Errorf("it is version %d, and this build reads 1", old.Version)
	}
	all := append(append([]*users.User(nil), was.Users...), old.Users...)
	if err := checkUsers(all); err != nil {
		return err
	}
	was.Users, was.Imported = all, true
	return nil
}

// checkUsers refuses a list that the user store would quietly shorten.
func checkUsers(list []*users.User) error {
	seen := map[string]bool{}
	for _, u := range list {
		switch {
		case u == nil || !users.ValidExtension(u.Extension) || u.Password == "":
			return errors.New("one of the accounts is not a usable one")
		case seen[u.Extension]:
			return fmt.Errorf("%s is there twice", u.Extension)
		}
		seen[u.Extension] = true
	}
	return nil
}

// strangers counts the accounts on our domain that the saved phones hold.
func strangers(cfg exchangeConfig) int {
	n := 0
	for _, p := range cfg.saved.Phones {
		for _, r := range baresip.ParseAll(p.Accounts) {
			if r.Err == nil && strings.EqualFold(r.Account.Domain, cfg.domain) {
				n++
			}
		}
	}
	return n
}
