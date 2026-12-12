// Package accounts gets a SIP account for a browser that has none, either from
// the switchboard in this process (Local) or from a separate websip-accounts
// server (Minter).
//
// It exists because a telephone that has never been set up has nobody to ask.
// The page opens, there is nothing in this browser's local storage, and
// without somewhere to get an account the only thing left is a box asking for
// credentials that whoever opened it very likely does not have. So the server
// asks for one on the browser's behalf and hands it over.
//
// What comes back is a baresip line, which is the form this program already
// reads. That is the whole of the coupling between the two servers: one line
// of text, over HTTP, on the loopback.
package accounts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Minter asks one server for accounts.
type Minter struct {
	base   string
	client *http.Client
}

// New points a minter at a websip-accounts server, given as a base URL such as
// "http://127.0.0.1:8081".
func New(base string) *Minter {
	return &Minter{
		base: strings.TrimSuffix(strings.TrimSpace(base), "/"),
		// Short. This runs while a browser is waiting to find out whether it
		// has a telephone, and a server that is not answering is better said
		// than waited on.
		client: &http.Client{Timeout: 5 * time.Second},
	}
}

// Where the accounts come from, for the log.
func (m *Minter) Where() string { return m.base }

// Mint asks for one account and returns it as a baresip line.
//
// The name is what goes out as the caller id on calls this account places. An
// empty one is allowed and leaves the account known by its own number. The
// address of the browser is not passed on: that server limits by who connects
// to it, which is always this one.
func (m *Minter) Mint(ctx context.Context, name, _ string) (string, error) {
	body, err := json.Marshal(struct {
		Name string `json:"name,omitempty"`
	}{Name: name})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		m.base+"/api/accounts", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	res, err := m.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("accounts: %s is not answering: %w", m.base, err)
	}
	defer res.Body.Close()

	// Bounded, because nothing on the other end of this should be large and a
	// server that has been replaced by something else must not be able to fill
	// this process with whatever it likes.
	raw, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return "", fmt.Errorf("accounts: reading the answer: %w", err)
	}
	var reply struct {
		Account string `json:"account"`
		Error   string `json:"error"`
	}
	// A body that does not parse is reported by status rather than by parse
	// error: what went wrong is far more likely to be the status.
	_ = json.Unmarshal(raw, &reply)

	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if reply.Error != "" {
			return "", fmt.Errorf("accounts: %s said %s: %s", m.base, res.Status, reply.Error)
		}
		return "", fmt.Errorf("accounts: %s said %s", m.base, res.Status)
	}
	line := strings.TrimSpace(reply.Account)
	if line == "" {
		return "", errors.New("accounts: the answer carried no account line")
	}
	if strings.ContainsAny(line, "\r\n") {
		// The line becomes one line of a configuration file. One that carries
		// its own newlines would silently become several accounts.
		return "", errors.New("accounts: the account line has a newline in it")
	}
	return line, nil
}
