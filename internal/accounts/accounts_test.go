package accounts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const line = `"482913" <sip:482913:hunter2@ws.belfabriek.app>;regint=300;audio_codecs=opus`

func serve(t *testing.T, h http.HandlerFunc) *Minter {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return New(s.URL)
}

func mint(t *testing.T, m *Minter, name string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return m.Mint(ctx, name, "")
}

func TestMintAsksTheRightQuestionAndReadsTheAnswer(t *testing.T) {
	var gotPath, gotMethod, gotName string
	m := serve(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotMethod = r.URL.Path, r.Method
		var body struct {
			Name string `json:"name"`
		}
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		gotName = body.Name
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]string{"account": line, "extension": "482913"})
	})

	got, err := mint(t, m, "Front desk")
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if got != line {
		t.Errorf("got %q, want %q", got, line)
	}
	if gotMethod != "POST" || gotPath != "/api/accounts" {
		t.Errorf("asked %s %s", gotMethod, gotPath)
	}
	if gotName != "Front desk" {
		t.Errorf("the name went over as %q", gotName)
	}
}

func TestATrailingSlashOnTheBaseUrlIsNotTwoSlashes(t *testing.T) {
	var gotPath string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		json.NewEncoder(w).Encode(map[string]string{"account": line})
	}))
	defer s.Close()

	if _, err := mint(t, New(s.URL+"/"), ""); err != nil {
		t.Fatalf("mint: %v", err)
	}
	if gotPath != "/api/accounts" {
		t.Errorf("asked for %q", gotPath)
	}
}

func TestARefusalIsReportedWithWhatItSaid(t *testing.T) {
	m := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		json.NewEncoder(w).Encode(map[string]string{
			"error": "accounts are being minted too fast from this address",
		})
	})
	_, err := mint(t, m, "")
	if err == nil {
		t.Fatal("a refusal came back as success")
	}
	if !strings.Contains(err.Error(), "too fast") {
		t.Errorf("the error does not say what the server said: %v", err)
	}
}

func TestARefusalWithNothingToSayStillReportsTheStatus(t *testing.T) {
	m := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		io.WriteString(w, "<html>a proxy got in the way</html>")
	})
	_, err := mint(t, m, "")
	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Errorf("a bad gateway came back as %v", err)
	}
}

func TestAnAnswerWithNoAccountInItIsAnError(t *testing.T) {
	// Better to say so than to configure a telephone with an empty line and
	// leave somebody wondering why it never registers.
	m := serve(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"extension": "482913"})
	})
	if _, err := mint(t, m, ""); err == nil {
		t.Fatal("an answer with no account line was accepted")
	}
}

func TestAnAccountLineWithANewlineIsRefused(t *testing.T) {
	// The line becomes one line of a configuration file. One that carries its
	// own newlines would quietly become several accounts, which is a way for
	// whatever is on the other end of this to configure a telephone with more
	// than it asked for.
	m := serve(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"account": line + "\n" + `"other" <sip:1:2@elsewhere>`,
		})
	})
	if _, err := mint(t, m, ""); err == nil {
		t.Fatal("an account line carrying a second account was accepted")
	}
}

func TestAServerThatIsNotThereIsReportedRatherThanWaitedOn(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := s.URL
	s.Close() // nothing is listening there now

	_, err := mint(t, New(url), "")
	if err == nil {
		t.Fatal("a server that is not running answered")
	}
	if !strings.Contains(err.Error(), "not answering") {
		t.Errorf("the error does not say what happened: %v", err)
	}
}

func TestAHugeAnswerDoesNotGetReadForever(t *testing.T) {
	m := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// A megabyte of nothing, from something that is not the account
		// service any more.
		io.CopyN(w, zeroes{}, 1<<20)
	})
	if _, err := mint(t, m, ""); err == nil {
		t.Fatal("a megabyte of rubbish was read as an account")
	}
}

type zeroes struct{}

func (zeroes) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}
