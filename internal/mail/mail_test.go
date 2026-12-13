package mail

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// request is one mail as Resend is asked to send it.
type request struct {
	From, Subject, Text string
	To                  []string
	Headers             map[string]string
}

// resend stands in for the API, and answers every mail with status and body.
func resend(t *testing.T, status int, body string) (*Sender, *request) {
	t.Helper()
	got := &request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer re_secret" ||
			r.Header.Get("Content-Type") != "application/json" || r.Header.Get("User-Agent") == "" {
			t.Errorf("asked with %s %v", r.Method, r.Header)
		}
		if err := json.NewDecoder(r.Body).Decode(got); err != nil {
			t.Error(err)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	s, err := New("re_secret", "Websip <no-reply@ws.example.com>")
	if err != nil {
		t.Fatal(err)
	}
	s.url = srv.URL
	return s, got
}

func TestACodeIsMailed(t *testing.T) {
	s, got := resend(t, 200, `{"id":"49a3999c"}`)
	if err := s.SendCode("mara@example.com", "KTRWMB"); err != nil {
		t.Fatal(err)
	}
	if got.From != "Websip <no-reply@ws.example.com>" || len(got.To) != 1 || got.To[0] != "mara@example.com" ||
		got.Subject == "" || got.Headers["Auto-Submitted"] != "auto-generated" {
		t.Errorf("asked to send %+v", got)
	}
	if !strings.Contains(got.Text, "Your code is KTRWMB\n") || strings.Contains(got.Text, "http") {
		t.Errorf("the mail is\n%s", got.Text)
	}
}

func TestAnOldAddressIsTold(t *testing.T) {
	s, got := resend(t, 200, `{"id":"49a3999c"}`)
	if err := s.SendChanged("mara@example.com", "482913"); err != nil {
		t.Fatal(err)
	}
	if got.To[0] != "mara@example.com" || !strings.Contains(got.Text, "The websip number 482913 has another email address now.\n") {
		t.Errorf("asked to send %+v", got)
	}
}

func TestARefusalIsAnErrorThatSaysWhy(t *testing.T) {
	s, _ := resend(t, 403, `{"statusCode":403,"name":"validation_error","message":"The domain is not verified"}`)
	err := s.SendCode("mara@example.com", "KTRWMB")
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "not verified") {
		t.Errorf("got %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "re_secret") {
		t.Error("the key is in the error")
	}
	s, _ = resend(t, 502, "<html>")
	if err := s.SendCode("mara@example.com", "KTRWMB"); err == nil {
		t.Error("it was taken for sent")
	}
}

func TestDoubtfulSettingsAreRefused(t *testing.T) {
	for _, c := range [][2]string{{"", "a@example.com"}, {"re_a\nb", "a@example.com"}, {"re_a", ""}, {"re_a", "nobody"}} {
		if _, err := New(c[0], c[1]); err == nil {
			t.Errorf("%q was accepted", c)
		}
	}
}
