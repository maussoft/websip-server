package main

import (
	"encoding/json"
	"fmt"

	"github.com/mevdschee/websip-server/internal/core"
	"github.com/mevdschee/websip-server/internal/push"
	"github.com/mevdschee/websip-server/internal/ws"
)

// coreState is the part of the state file that belongs to the core.
type coreState struct {
	Accounts []core.Account `json:"accounts"`
	// Subscriptions is how to notify them, by device.
	Subscriptions map[string][]push.Subscription `json:"subscriptions,omitempty"`
}

// saveCore gathers it. A subscription only goes along for a device that has an
// account, so what others post is gone after a restart.
func saveCore(accounts *core.Accounts, ringer *push.Ringer) (json.RawMessage, error) {
	c := coreState{Accounts: accounts.Snapshot(), Subscriptions: map[string][]push.Subscription{}}
	if ringer != nil {
		for _, a := range c.Accounts {
			if subs := ringer.Store().List(a.Device); len(subs) > 0 {
				c.Subscriptions[a.Device] = subs
			}
		}
	}
	return json.Marshal(c)
}

// restoreCore puts it back. Anything doubtful about the accounts is an error,
// because going on without one and then saving is how it is lost.
func restoreCore(raw json.RawMessage, accounts *core.Accounts, ringer *push.Ringer) error {
	if len(raw) == 0 {
		return nil
	}
	var c coreState
	if err := json.Unmarshal(raw, &c); err != nil {
		return fmt.Errorf("the accounts in the state file are not readable: %w", err)
	}
	if err := accounts.Restore(c.Accounts); err != nil {
		return err
	}
	if ringer != nil {
		for device, subs := range c.Subscriptions {
			for _, sub := range subs {
				if sub.Valid() == nil {
					ringer.Store().Add(device, sub)
				}
			}
		}
	}
	return nil
}

// socket is a client of the core on a WebSocket.
type socket struct{ c *ws.Conn }

func (s socket) Read() (binary bool, data []byte, err error) {
	op, data, err := s.c.ReadMessage()
	return op == ws.OpBinary, data, err
}

func (s socket) Write(binary bool, data []byte) error {
	if binary {
		return s.c.WriteMessage(ws.OpBinary, data)
	}
	return s.c.WriteMessage(ws.OpText, data)
}

func (s socket) Ping() error         { return s.c.Ping() }
func (s socket) Close(reason string) { s.c.Close(ws.CloseNormal, reason) }
