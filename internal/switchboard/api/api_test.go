package api_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mevdschee/websip-server/internal/switchboard"
	"github.com/mevdschee/websip-server/internal/switchboard/api"
	"github.com/mevdschee/websip-server/internal/users"
)

const domain = "ws.belfabriek.app"

func bench(t *testing.T, perMinute int) (http.Handler, *users.Store) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := users.New(domain, 0, log)
	board := switchboard.New(switchboard.Config{Domain: domain, Users: store, Log: log})
	server := api.New(api.Config{
		Users: store, Board: board, Domain: domain,
		Transport: "udp", Outbound: "sip:127.0.0.1:5060", Regint: 300,
		PerMinute: perMinute, Log: log,
	})
	return server.Handler(), store
}

type minted struct {
	Extension string `json:"extension"`
	Name      string `json:"name"`
	Password  string `json:"password"`
	Domain    string `json:"domain"`
	Account   string `json:"account"`
	Codec     string `json:"codec"`
}

func mint(t *testing.T, h http.Handler, body string) (*httptest.ResponseRecorder, minted) {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest("POST", "/api/accounts", nil)
	} else {
		r = httptest.NewRequest("POST", "/api/accounts", strings.NewReader(body))
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	var out minted
	json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

func TestMintingAnAccountWithNothingToSay(t *testing.T) {
	// The whole point: a client with no account and nobody to ask asks for
	// one, with an empty request, and can use what comes back.
	h, store := bench(t, 100)
	w, got := mint(t, h, "")
	if w.Code != http.StatusCreated {
		t.Fatalf("minting got %d: %s", w.Code, w.Body)
	}
	if !users.ValidExtension(got.Extension) {
		t.Errorf("extension is %q", got.Extension)
	}
	if got.Password == "" || got.Domain != domain || got.Codec != "opus" {
		t.Errorf("came back as %+v", got)
	}
	if got.Name != got.Extension {
		t.Errorf("an account with no name should be known by its number, not %q", got.Name)
	}
	if store.Count() != 1 {
		t.Errorf("the store holds %d accounts, want 1", store.Count())
	}
}

func TestTheAccountLineIsUsableAsItStands(t *testing.T) {
	h, _ := bench(t, 100)
	_, got := mint(t, h, `{"name":"Front desk"}`)
	if got.Name != "Front desk" {
		t.Errorf("name came back as %q", got.Name)
	}
	line := got.Account
	for _, want := range []string{
		`"Front desk" <sip:` + got.Extension + ":" + got.Password + "@" + domain + ">",
		";regint=300",
		`;outbound="sip:127.0.0.1:5060"`,
		";audio_codecs=opus",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("the account line does not contain %q:\n  %s", want, line)
		}
	}
}

func TestThereIsNoWayToReadAPasswordBack(t *testing.T) {
	// An endpoint that hands a password back with no password on it is an
	// endpoint that hands every password back, given nine hundred thousand
	// tries. Minting is the only place one is ever given out.
	h, _ := bench(t, 100)
	_, got := mint(t, h, "")
	for _, path := range []string{
		"/api/accounts", "/api/accounts/" + got.Extension, "/api/users",
	} {
		r := httptest.NewRequest("GET", path, nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code == http.StatusOK && strings.Contains(w.Body.String(), got.Password) {
			t.Errorf("GET %s handed the password back", path)
		}
	}
}

func TestStatsSaysWhatIsGoingOnAndNoMore(t *testing.T) {
	h, _ := bench(t, 100)
	_, got := mint(t, h, "")

	r := httptest.NewRequest("GET", "/api/stats", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("stats got %d", w.Code)
	}
	body := w.Body.String()
	var out struct {
		Domain        string `json:"domain"`
		Accounts      int    `json:"accounts"`
		Registrations int    `json:"registrations"`
		Calls         []any  `json:"calls"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("stats is not JSON: %v", err)
	}
	if out.Accounts != 1 || out.Registrations != 0 || out.Domain != domain {
		t.Errorf("stats came back as %+v", out)
	}
	if strings.Contains(body, got.Password) {
		t.Error("the stats contain a password")
	}
	if strings.Contains(body, got.Extension) {
		t.Error("the stats list the extensions, which is a directory of numbers to ring")
	}
}

func TestMintingIsRateLimited(t *testing.T) {
	// There is no password on this endpoint by design, so the only thing
	// between it and a full disk is how fast one address may ask.
	h, store := bench(t, 3)
	for i := 0; i < 3; i++ {
		if w, _ := mint(t, h, ""); w.Code != http.StatusCreated {
			t.Fatalf("request %d got %d, want 201", i, w.Code)
		}
	}
	w, _ := mint(t, h, "")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("the fourth request got %d, want 429", w.Code)
	}
	if store.Count() != 3 {
		t.Errorf("%d accounts were minted past the limit", store.Count()-3)
	}
}

func TestAFullSystemSaysSoRatherThanFailing(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := users.New(domain, 1, log)
	board := switchboard.New(switchboard.Config{Domain: domain, Users: store, Log: log})
	h := api.New(api.Config{Users: store, Board: board, Domain: domain, PerMinute: 100, Log: log}).Handler()

	if w, _ := mint(t, h, ""); w.Code != http.StatusCreated {
		t.Fatalf("the first account got %d", w.Code)
	}
	w, _ := mint(t, h, "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("minting past the limit got %d, want 503", w.Code)
	}
	if !strings.Contains(w.Body.String(), "room") {
		t.Errorf("the refusal does not say why: %s", w.Body)
	}
}

func TestABodyThatIsNotJSONIsRefused(t *testing.T) {
	h, _ := bench(t, 100)
	w, _ := mint(t, h, "this is not json")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("a bad body got %d, want 400", w.Code)
	}
}

func TestVersionSaysWhichBuildIsAnswering(t *testing.T) {
	h, _ := bench(t, 100)
	r := httptest.NewRequest("GET", "/api/version", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("version got %d", w.Code)
	}
	var out map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["name"] != "websip-accounts" {
		t.Errorf("version came back as %v", out)
	}
}

func TestAnUnknownEndpointSaysWhatThereIs(t *testing.T) {
	h, _ := bench(t, 100)
	r := httptest.NewRequest("GET", "/nothing/here", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("got %d, want 404", w.Code)
	}
	if !strings.Contains(w.Body.String(), "/api/accounts") {
		t.Errorf("the answer does not say what there is: %s", w.Body)
	}
}
