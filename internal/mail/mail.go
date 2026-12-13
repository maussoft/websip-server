// Package mail sends the codes that confirm an email address, and word of a
// changed one, through the API of Resend.
package mail

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"strings"
	"time"
)

// endpoint is where Resend takes a mail. See https://resend.com/docs.
const endpoint = "https://api.resend.com/emails"

// patience is how long handing over one mail may take, all of it together.
// Somebody is looking at a button they have just pressed.
const patience = 20 * time.Second

// Sender sends mail.
type Sender struct {
	key, from string
	url       string
	client    *http.Client
}

// New checks the settings. It does not connect. from is who the mail is from: an
// address, with or without a name, on a domain that Resend has verified.
func New(key, from string) (*Sender, error) {
	if key == "" || strings.ContainsAny(key, " \t\r\n") {
		return nil, errors.New("that is not a key for the Resend API")
	}
	if _, err := mail.ParseAddress(from); err != nil {
		return nil, fmt.Errorf("%q is not an address to send mail from", from)
	}
	return &Sender{key: key, from: from, url: endpoint, client: &http.Client{Timeout: patience}}, nil
}

// SendCode mails a code, and returns once Resend has taken it.
func (s *Sender) SendCode(to, code string) error {
	// No link, because a link could open in another browser than the one that is
	// waiting for the code.
	return s.send(to, "Your websip code", "Your code is "+code+`

Enter it in websip to confirm your email address. It works for 15 minutes.

If you did not ask for this you can ignore it. Do not give the code to
anybody: whoever has it can use your username.
`)
}

// SendChanged tells an address that an account does not belong to it any more.
func (s *Sender) SendChanged(to, username string) error {
	return s.send(to, "Your websip email address was changed", "The websip account "+username+` has another email address now.
This one can no longer be used to log in to it.

If you did this, you are done. If you did not, somebody has used websip on
your device. Change the address back there, under Settings.
`)
}

func (s *Sender) send(to, subject, text string) error {
	body, err := json.Marshal(map[string]any{
		"from": s.from, "to": []string{to}, "subject": subject, "text": text,
		// So that nobody's out of office answers it.
		"headers": map[string]string{"Auto-Submitted": "auto-generated"},
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, s.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "websip-server")
	res, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode/100 == 2 {
		return nil
	}
	// It says what is wrong, such as a domain that was not verified.
	var said struct {
		Message string `json:"message"`
	}
	_ = json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&said)
	return fmt.Errorf("resend answered %s: %s", res.Status, said.Message)
}
