// Package accounts gives a browser that has no SIP account one on the
// switchboard, as a baresip line, which is the form the rest of this program
// reads.
package accounts

import (
	"context"
	"errors"
	"log/slog"

	"github.com/mevdschee/websip-server/internal/limit"
	"github.com/mevdschee/websip-server/internal/users"
)

// ErrTooFast reports an address that is asking for accounts faster than it is
// allowed to.
var ErrTooFast = errors.New("accounts are being handed out too fast to this address, try again in a minute")

// ErrNotSaved reports an account that was made and could not be kept.
var ErrNotSaved = errors.New("the new account could not be saved")

// Config is what goes into an account line, and how fast one address may
// have them.
type Config struct {
	Domain    string
	Transport string
	Outbound  string
	Regint    int
	// PerMinute is how many accounts one address may have in a minute. Nobody
	// is asked who they are, so this and the limit on how many there can be
	// are all that stands between a stranger and every number there is.
	PerMinute int
	// Save writes the accounts down. One is only handed out once it has been,
	// because the browser keeps what it is given and never asks again: a crash
	// before the next write would leave it with a number that does not exist.
	Save func() error
	Log  *slog.Logger
}

// Minter hands out accounts.
type Minter struct {
	users  *users.Store
	cfg    Config
	limits *limit.Limiter
}

// New makes one on the given users.
func New(store *users.Store, cfg Config) *Minter {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.PerMinute <= 0 {
		cfg.PerMinute = 10
	}
	if cfg.Regint <= 0 {
		cfg.Regint = 300
	}
	return &Minter{users: store, cfg: cfg, limits: limit.New(cfg.PerMinute)}
}

// Mint makes one account and returns it as a baresip line. This is the only
// place a password is ever given out.
func (m *Minter) Mint(_ context.Context, name, from string) (string, error) {
	if !m.limits.Allow(limit.Address(from)) {
		return "", ErrTooFast
	}
	u, err := m.users.Mint(name)
	if err != nil {
		return "", err
	}
	if m.cfg.Save != nil {
		if err := m.cfg.Save(); err != nil {
			m.users.Delete(u.Extension)
			m.cfg.Log.Error("an account could not be written down, so it was not handed out", "err", err)
			return "", ErrNotSaved
		}
	}
	// Who it went to is left out on purpose. The address of somebody's browser
	// beside their number is not something a log needs to hold.
	m.cfg.Log.Info("account minted", "extension", u.Extension)
	return u.AccountLine(m.cfg.Domain, m.cfg.Transport, m.cfg.Outbound, m.cfg.Regint), nil
}
