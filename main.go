// Command websip-server is a telephone in a browser.
//
// A page opens one WebSocket to this process, hands it the SIP accounts it was
// configured with, and this server registers them. Calls that arrive ring the
// page; the dialer places calls out over whichever account is picked. The
// audio goes over that same socket, and the server never decodes any of it, so
// it needs no cgo and no dependencies outside the standard library.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mevdschee/websip-server/internal/accounts"
	"github.com/mevdschee/websip-server/internal/phone"
	"github.com/mevdschee/websip-server/internal/push"
	"github.com/mevdschee/websip-server/internal/state"
	"github.com/mevdschee/websip-server/internal/switchboard/sdp"
	"github.com/mevdschee/websip-server/internal/ws"
)

//go:embed web
var embeddedWeb embed.FS

// validPhoneID checks the identifier a browser gives itself.
//
// It is generated in the browser and kept in its local storage; the server
// never issues one and never writes one down. It is opaque here, so only its
// shape matters: enough of it to be unguessable, because anyone who has it can
// make that telephone ring, and short enough not to be a place to put anything
// else.
func validPhoneID(id string) bool {
	if len(id) < 16 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			continue
		}
		return false
	}
	return true
}

func main() {
	addr := flag.String("addr", ":8080", "address to listen on")
	dev := flag.Bool("dev", false, "serve web assets from ./web instead of the embedded copy")
	certFile := flag.String("cert", "", "TLS certificate file")
	keyFile := flag.String("key", "", "TLS key file")
	selfTLS := flag.Bool("tls", false, "serve https with a self-signed certificate generated at startup")
	tlsHosts := flag.String("tls-hosts", "localhost,127.0.0.1,::1", "comma separated names and IPs to put in the self-signed certificate")
	maxPhones := flag.Int("max-phones", 0, "how many browsers may hold accounts at once, 0 for no limit")
	maxSubscribed := flag.Int("max-subscribed", 10000, "how many phones to remember notification subscriptions for; this one is fed by unauthenticated posts, so it is bounded")
	maxAccounts := flag.Int("max-accounts", 10, "how many SIP accounts one browser may configure")
	bitrate := flag.Int("bitrate", 16000, "Opus bitrate in bits per second")
	frameMs := flag.Int("frame-ms", 20, "Opus frame duration in milliseconds")
	sipPorts := flag.String("sip-rtp", "40000-40200", "UDP port range for call audio")
	sipHost := flag.String("sip-host", "", "public address to advertise to the SIP server, when it cannot be worked out")
	ownSwitchboard := flag.Bool("switchboard", true, "run a switchboard of our own, which gives a browser with no account a number and puts calls through between them")
	domain := flag.String("domain", "ws.belfabriek.app", "the SIP domain the switchboard's accounts belong to; changing it changes who every account is")
	sipAddr := flag.String("sip", "127.0.0.1:5060", "address the switchboard answers SIP on, UDP and TCP both")
	maxExtensions := flag.Int("max-extensions", 1000, "how many accounts the switchboard may hand out in total, 0 for no limit")
	mintRate := flag.Int("mint-rate", 10, "how many accounts one address may be given per minute")
	opusBitrate := flag.Int("opus-bitrate", 12000, "Opus bitrate the switchboard asks for in a call, in bits per second")
	opusRate := flag.Int("opus-rate", 8000, "sample rate the switchboard asks for in a call, in hertz; 8000 is narrowband speech")
	importFrom := flag.String("import-accounts", "", "directory holding the state.json and state.key of a websip-accounts server, whose accounts are taken over the first time this runs; the files are only read")
	mintFrom := flag.String("mint", "", "base url of a separate websip-accounts server, such as http://127.0.0.1:8081, to use instead of our own switchboard")
	sipPark := flag.Duration("sip-park", 180*24*time.Hour, "how long to keep the accounts registered after their page closes, so a call can still wake it")
	sipRing := flag.Duration("sip-ring", 30*time.Second, "how long to hold an incoming call ringing while a notified phone wakes up")
	pushEnabled := flag.Bool("push", true, "let a browser subscribe to be notified when its telephone rings")
	pushKey := flag.String("push-key", defaultKeyPath(), "file holding the VAPID keypair, generated on first use")
	pushSubject := flag.String("push-subject", "", "contact address for the VAPID token, a mailto: or https: url; empty uses the site the browser subscribed on")
	pushLocal := flag.Bool("push-local", false, "allow push endpoints on private addresses, for a push service on a test bench")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	var webFS fs.FS
	if *dev {
		webFS = os.DirFS("web")
		log.Info("serving web assets from disk", "dir", "./web")
	} else {
		sub, err := fs.Sub(embeddedWeb, "web")
		if err != nil {
			log.Error("embedded assets unavailable", "err", err)
			os.Exit(1)
		}
		webFS = sub
	}

	low, high, err := parsePortRange(*sipPorts)
	if err != nil {
		log.Error("bad -sip-rtp range", "err", err)
		os.Exit(1)
	}

	var ringer *push.Ringer
	if *pushEnabled {
		ringer = newRinger(pushConfig{
			path:       *pushKey,
			subject:    *pushSubject,
			allowLocal: *pushLocal,
			maxPhones:  *maxSubscribed,
			ttl:        *sipRing,
		}, log)
	}
	// A typed nil in an interface is not nil, and a phone that thinks it has
	// somewhere to push would ring nobody, forever.
	var pusher phone.Pusher
	if ringer != nil {
		pusher = ringer
	}

	// Where what a restart would otherwise cost is kept. It is not a setting:
	// a telephone that stops working when the machine reboots is not a
	// telephone, and there is no interesting answer to whether that should be
	// true on one server and not another.
	stateFile, err := openState(log)
	if err != nil {
		log.Error("cannot keep state, so a restart will silence every phone", "err", err)
		os.Exit(1)
	}

	ownBoard := *ownSwitchboard && *mintFrom == ""
	if *importFrom != "" && !ownBoard {
		log.Error("-import-accounts is for our own switchboard, which -mint and -switchboard=false turn off")
		os.Exit(1)
	}
	saved, err := load(stateFile, ownBoard, log)
	if err != nil {
		log.Error("cannot read the state, and it holds accounts nobody else has, so nothing "+
			"was touched; put back the state.key it was written with, or move the file away "+
			"to start with no accounts", "path", stateFile.Path(), "err", err)
		os.Exit(1)
	}

	// Somewhere to get an account for a browser that has never had one. It is
	// left as a nil interface rather than a nil pointer when there is nowhere
	// to ask, because a typed nil in an interface is not nil and would be
	// called.
	var minter phone.Minter
	var board *exchange
	var keeper *state.Keeper
	switch {
	case *mintFrom != "":
		m := accounts.New(*mintFrom)
		minter = m
		log.Info("using a separate account server, so our own switchboard is off", "from", m.Where())
	case ownBoard:
		// Before any phone is brought back, so that the first thing a restored
		// phone does, which is register, finds somebody answering.
		board, err = startExchange(exchangeConfig{
			domain: *domain, addr: *sipAddr, maxAccounts: *maxExtensions, mintRate: *mintRate,
			opus:       sdp.Options{PlaybackRate: *opusRate, Bitrate: *opusBitrate, FEC: true},
			importFrom: *importFrom, saved: saved,
			save: func() error { return keeper.Write() },
		}, log)
		if err != nil {
			log.Error("the switchboard cannot run; pass -switchboard=false to do without it", "err", err)
			os.Exit(1)
		}
		minter = board.minter
	}

	phones := phone.New(phone.Config{
		Audio: phone.AudioConfig{
			SampleRate: 48000,
			Channels:   1,
			FrameMs:    *frameMs,
			Bitrate:    *bitrate,
		},
		RTPLow:       low,
		RTPHigh:      high,
		PublicHost:   *sipHost,
		MaxAccounts:  *maxAccounts,
		MaxPhones:    *maxPhones,
		PingInterval: 10 * time.Second,
		Park:         *sipPark,
		RingWait:     *sipRing,
		Minter:       minter,
		Pusher:       pusher,
		Logger:       log,
	})
	log.Info("sip ready", "rtp_ports", *sipPorts, "park", *sipPark, "max_accounts", *maxAccounts)

	// The way back out of a parked registration. Accounts are held after the
	// page closes only because a notification can bring it back, so when the
	// last subscription for a phone goes the reason to hold them goes with it.
	if ringer != nil {
		ringer.Store().WhenEmpty(phones.Unsubscribed)
	}

	restore(saved.Phones, phones, ringer, log)
	keeper = state.NewKeeper(stateFile, func() (state.Contents, error) {
		return collect(phones, ringer, board, saved.Switchboard)
	}, state.Every, log)
	// Write once now rather than leaving the first attempt five minutes away:
	// a directory this cannot write to should be a line in the log at startup,
	// not a surprise after the next reboot.
	if err := keeper.Write(); err != nil {
		log.Error("cannot write the state file, so a restart will silence every phone",
			"path", stateFile.Path(), "err", err)
		log.Error("give the service somewhere to write it, with StateDirectory= in the " +
			"systemd unit, or run it from a directory it owns")
	}
	log.Info("keeping state", "path", stateFile.Path(), "every", state.Every)

	upgrader := &ws.Upgrader{
		// An Opus packet at these settings is well under 200 bytes, and the
		// accounts text is a few lines of SIP addresses; 8 KiB is generous and
		// still refuses anything that looks like an attack.
		MaxMessageSize: 8 << 10,
		ReadTimeout:    30 * time.Second,
		WriteTimeout:   10 * time.Second,
	}

	page, err := fs.ReadFile(webFS, "index.html")
	if err != nil && !*dev {
		log.Error("index.html missing from assets", "err", err)
		os.Exit(1)
	}

	build := buildStamp(webFS)
	log.Info("serving web assets", "build", build, "revision", revision())

	mux := routes(serverDeps{
		phones:   phones,
		upgrader: upgrader,
		webFS:    webFS,
		dev:      *dev,
		page:     page,
		ringer:   ringer,
		board:    board,
		build:    build,
		log:      log,
	})

	tlsConfig := &tls.Config{}
	useTLS := *certFile != ""
	if *selfTLS && *certFile == "" {
		cert, fingerprint, err := selfSignedCert(strings.Split(*tlsHosts, ","))
		if err != nil {
			log.Error("could not generate certificate", "err", err)
			os.Exit(1)
		}
		tlsConfig.Certificates = []tls.Certificate{cert}
		useTLS = true
		log.Info("generated self-signed certificate", "hosts", *tlsHosts, "sha256", fingerprint)
		log.Info("the browser will warn about it; accepting the warning still yields a secure context")
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig:         tlsConfig,
		// Hijacking a connection needs HTTP/1.1, so keep HTTP/2 off even
		// when serving TLS.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		scheme := "http"
		if useTLS {
			scheme = "https"
		}
		log.Info("listening", "addr", *addr, "url", scheme+"://"+displayHost(*addr)+"/")
		var err error
		if useTLS {
			// Empty strings make ListenAndServeTLS use TLSConfig.Certificates.
			err = srv.ListenAndServeTLS(*certFile, *keyFile)
		} else {
			err = srv.ListenAndServe()
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("server stopped", "err", err)
			stop()
		}
	}()

	<-ctx.Done()
	log.Info("shutting down")
	// Write before unregistering, because Shutdown empties the manager and
	// there would be nothing left to write down afterwards.
	keeper.Stop()
	last, lastErr := collect(phones, ringer, board, saved.Switchboard)
	// Unregister next. A registrar that is not told keeps sending calls at a
	// process that has gone, and the caller hears nothing at all.
	phones.Shutdown()
	// The switchboard goes after the phones, because it is the registrar most
	// of them have just said goodbye to.
	if board != nil {
		board.stop()
		// And once more, now that the phones in here have signed off. Their
		// ports are gone, and a registration for one would send the first
		// callers after a restart to nobody.
		if lastErr == nil {
			last.Switchboard, lastErr = board.snapshot()
		}
		if lastErr == nil {
			lastErr = stateFile.Save(last)
		}
		if lastErr != nil {
			log.Error("could not write the state file", "path", stateFile.Path(), "err", lastErr)
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

// displayHost turns a listen address into one that can be typed into a browser.
// ":8080" is every interface, which is not an address anybody can open, so it
// becomes localhost; anything already naming a host is left alone.
func displayHost(addr string) string {
	if strings.HasPrefix(addr, ":") {
		return "localhost" + addr
	}
	return addr
}

// collect is everything worth surviving a restart, gathered from the places
// that hold it. Without a switchboard of our own, what one left in the file
// earlier is passed through as it was.
func collect(phones *phone.Manager, ringer *push.Ringer, board *exchange, idle json.RawMessage) (state.Contents, error) {
	var subs map[string][]push.Subscription
	if ringer != nil {
		subs = ringer.Store().All()
	}
	saved := phones.Export()
	out := make([]state.Phone, 0, len(saved))
	for _, s := range saved {
		out = append(out, state.Phone{
			ID: s.ID, Accounts: s.Accounts, Seen: s.Seen, Subs: subs[s.ID],
		})
	}
	c := state.Contents{Phones: out, Switchboard: idle}
	if board != nil {
		var err error
		if c.Switchboard, err = board.snapshot(); err != nil {
			return state.Contents{}, err
		}
	}
	return c, nil
}

// load reads what the last run was holding.
//
// A file it cannot read is moved aside when there are only phones to lose,
// since each of them comes back with a visit. Accounts do not, so a server
// with a switchboard of its own gets the error instead and has to stop.
func load(f *state.File, accounts bool, log *slog.Logger) (state.Contents, error) {
	saved, err := f.Load()
	if err == nil {
		return saved, nil
	}
	if accounts {
		return state.Contents{}, err
	}
	// Do not write over it. A file this build cannot read is nearly always
	// one a later build wrote, and going back to an older binary for an
	// afternoon should not destroy what the newer one was holding. It is
	// moved aside so the next write has somewhere to go and the old one is
	// still there to go back to.
	aside := f.Path() + ".unreadable"
	if renameErr := os.Rename(f.Path(), aside); renameErr != nil {
		log.Error("could not read the state file and could not move it aside",
			"path", f.Path(), "err", err, "move", renameErr)
	} else {
		log.Error("could not read the state file, so it was moved aside and this "+
			"run starts fresh", "path", f.Path(), "moved_to", aside, "err", err)
	}
	return state.Contents{}, nil
}

// restore puts back what the last run was holding.
//
// The subscriptions go in first, because whether an account is worth bringing
// back is decided by whether there is anywhere to notify: a registration held
// for a browser that cannot be woken only means a caller waits on it. That is
// the same rule a page closing goes through, which is the point. A restart
// should look, from the outside, like nothing happened.
func restore(saved []state.Phone, phones *phone.Manager, ringer *push.Ringer, log *slog.Logger) {
	if len(saved) == 0 {
		return
	}
	back, skipped := 0, 0
	for _, p := range saved {
		if !validPhoneID(p.ID) {
			continue
		}
		if ringer != nil {
			for _, sub := range p.Subs {
				if sub.Valid() == nil {
					ringer.Store().Add(p.ID, sub)
				}
			}
		}
		if ringer == nil || !ringer.Subscribed(p.ID) {
			// Nothing to wake, so holding the registration would only mean a
			// caller waiting on a telephone that cannot ring.
			skipped++
			continue
		}
		if phones.Restore(phone.Saved{ID: p.ID, Accounts: p.Accounts, Seen: p.Seen}) {
			back++
		} else {
			skipped++
		}
	}
	log.Info("brought back the phones from the state file", "phones", back, "skipped", skipped)
}

// parsePortRange reads a "low-high" pair of UDP ports for call audio.
func parsePortRange(s string) (low, high int, err error) {
	lowText, highText, ok := strings.Cut(s, "-")
	if !ok {
		return 0, 0, fmt.Errorf("want low-high, got %q", s)
	}
	if low, err = strconv.Atoi(strings.TrimSpace(lowText)); err != nil {
		return 0, 0, err
	}
	if high, err = strconv.Atoi(strings.TrimSpace(highText)); err != nil {
		return 0, 0, err
	}
	// One call takes two ports, RTP and the RTCP above it.
	if low < 1024 || high > 65534 || high-low < 1 {
		return 0, 0, fmt.Errorf("%q is not a usable range", s)
	}
	return low, high, nil
}

// selfSignedCert mints a certificate for the given names so a phone can be
// tested over https on a hostname the browser would otherwise refuse to treat
// as a secure context. It returns the SHA-256 fingerprint for verification.
func selfSignedCert(hosts []string) (tls.Certificate, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, "", err
	}
	tmpl := x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{Organization: []string{"websip-server"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(1, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	for _, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		if ip := net.ParseIP(h); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, h)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	sum := sha256.Sum256(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, hex.EncodeToString(sum[:]), nil
}

// buildStamp fingerprints the web assets this binary is actually serving.
//
// "The deploy did not seem to take" is the first thing anybody says when a
// change does not show up, and until there is something to compare there is no
// way to tell a stale binary from a stale browser from a change that never
// worked. This is that something: it is printed at startup and served at
// /api/version, so one curl says which build is answering.
func buildStamp(webFS fs.FS) string {
	sum := sha256.New()
	// WalkDir visits in lexical order, so the same assets always hash the same.
	fs.WalkDir(webFS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, err := fs.ReadFile(webFS, path)
		if err != nil {
			return nil
		}
		fmt.Fprintf(sum, "%s:%x\n", path, sha256.Sum256(b))
		return nil
	})
	return hex.EncodeToString(sum.Sum(nil))[:12]
}

// revision is what the toolchain recorded about the checkout this was built
// from. It is empty for a build made outside a repository.
func revision() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	var rev, modified string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if rev == "" {
		return ""
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if modified == "true" {
		rev += "-dirty"
	}
	return rev
}

// serverDeps is everything the HTTP routes need, gathered so tests can build
// the same handler main does.
type serverDeps struct {
	phones   *phone.Manager
	upgrader *ws.Upgrader
	webFS    fs.FS
	dev      bool
	page     []byte
	ringer   *push.Ringer
	board    *exchange // nil without a switchboard of our own
	build    string
	log      *slog.Logger
}

// pushConfig is what the notifications need to get going.
type pushConfig struct {
	path       string
	subject    string
	allowLocal bool
	maxPhones  int
	ttl        time.Duration
}

// newRinger builds the notification sender, or says why there will not be one.
//
// The keypair is this server's own identity to the push services, and every
// subscription a browser has made is bound to it, so it is generated once and
// then kept. Not being able to keep it is not a reason to refuse to run: the
// telephone is the service and this is an extra on top of it, so a key that
// cannot be written costs the extra and says so loudly, rather than taking
// every call on the machine down with it.
func newRinger(cfg pushConfig, log *slog.Logger) *push.Ringer {
	key, created, err := push.LoadKey(cfg.path)
	if err != nil {
		log.Error("notifications are off: no usable push key", "path", cfg.path, "err", err)
		log.Error("give the service somewhere to write it, with StateDirectory= in the " +
			"systemd unit, or point -push-key at a writable file, or pass -push=false")
		return nil
	}
	if created {
		log.Info("generated a push keypair", "path", cfg.path)
	}
	sender := push.NewSender(key, cfg.subject, push.Client(cfg.allowLocal))
	log.Info("push enabled", "key", key.Public())
	return push.NewRinger(sender, push.NewStore(cfg.maxPhones, 8), cfg.ttl, log)
}

// defaultKeyPath is where the push keypair lives when nobody says otherwise.
// systemd hands a service a directory of its own to keep state in, so a unit
// only has to name it with StateDirectory= and this finds it; anywhere else
// the key lands in the working directory.
func defaultKeyPath() string {
	return filepath.Join(stateDir(), "vapid.key")
}

// openState finds the key the state is sealed under and opens the file with
// it. The key lives beside the state unless the environment supplied one, in
// which case it is not written down at all.
func openState(log *slog.Logger) (*state.File, error) {
	key, created, err := state.LoadKey(defaultKeyStatePath())
	if err != nil {
		return nil, err
	}
	switch {
	case os.Getenv(state.KeyEnv) != "":
		log.Info("the state is encrypted with the key from the environment", "env", state.KeyEnv)
	case created:
		log.Info("generated a key to encrypt the state with", "path", defaultKeyStatePath())
		fallthrough
	default:
		// Worth saying once at startup rather than leaving somebody to work it
		// out from a hexdump: what is protected, and what is not.
		log.Info("the state holds the SIP accounts and is encrypted beside its own key, "+
			"which protects it in a backup and not from anyone who can read the directory; "+
			"set "+state.KeyEnv+" to keep the key off this disk", "key", defaultKeyStatePath())
	}
	return state.Open(defaultStatePath(), key, log)
}

// defaultKeyStatePath is where the key to the state file lives when nothing
// else supplies one.
func defaultKeyStatePath() string {
	return filepath.Join(stateDir(), "state.key")
}

// defaultStatePath is where the accounts and subscriptions are kept, and it
// follows the signing key: systemd hands a service a directory of its own and
// names it in STATE_DIRECTORY, so a unit only has to say StateDirectory= and
// both land in it. Anywhere else they land in the working directory.
func defaultStatePath() string {
	return filepath.Join(stateDir(), "state.json")
}

func stateDir() string {
	dir := os.Getenv("STATE_DIRECTORY")
	if dir == "" {
		return "."
	}
	// systemd allows a list of them, and the first is the one that is ours.
	if i := strings.IndexByte(dir, ':'); i >= 0 {
		dir = dir[:i]
	}
	return dir
}

// sameOrigin keeps another site from arranging notifications through this one.
// A browser sends Origin on every POST, so a missing one is not a browser.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	host := origin
	if i := strings.Index(host, "://"); i >= 0 {
		host = host[i+3:]
	}
	if i := strings.IndexAny(host, "/?#"); i >= 0 {
		host = host[:i]
	}
	return strings.EqualFold(host, r.Host)
}

// siteOrigin is the address this page is served on, which stands in for the
// contact address VAPID asks a sender to publish about itself.
func siteOrigin(r *http.Request) string {
	if o := r.Header.Get("Origin"); o != "" && sameOrigin(r) {
		return o
	}
	scheme := "http"
	if overTLS(r) {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// browserAddr is the address a request came from. Behind a proxy on this
// machine that is the last entry in X-Forwarded-For, which is the one the proxy
// wrote itself; anything before it is whatever the browser claimed. From
// anywhere else the header is not believed at all.
func browserAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return host
	}
	lines := r.Header.Values("X-Forwarded-For")
	if len(lines) == 0 {
		return host
	}
	hops := strings.Split(lines[len(lines)-1], ",")
	if ip := net.ParseIP(strings.TrimSpace(hops[len(hops)-1])); ip != nil {
		return ip.String()
	}
	return host
}

// overTLS reports whether the browser is talking https, which behind a proxy
// only the forwarded header can say.
func overTLS(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

// routes wires the three things this server does: serve the telephone, carry
// its calls, and report what it is carrying.
func routes(d serverDeps) *http.ServeMux {
	mux := http.NewServeMux()

	// Everything not matched below is a static asset.
	mux.Handle("GET /", http.FileServer(http.FS(d.webFS)))

	// The service worker is the one asset that must never be served stale. A
	// browser goes on running the copy it already has until it fetches a
	// different one, and it only looks when it is not told to use the cache,
	// so a handset can sit on a worker from a deploy ago and ring for nobody.
	mux.HandleFunc("GET /sw.js", func(w http.ResponseWriter, r *http.Request) {
		b, err := fs.ReadFile(d.webFS, "sw.js")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(b)
	})

	// The telephone. There is one page and one address for it: which phone
	// this browser is, is kept in the browser, so there is nothing in the URL
	// to be shared, bookmarked, or read over somebody's shoulder.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		page := d.page
		if d.dev {
			// Reread on every request so edits show up without a restart.
			if b, err := fs.ReadFile(d.webFS, "index.html"); err == nil {
				page = b
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(page)
	})

	// The one socket. Accounts, registrations, the SIP log, the caller id and
	// the audio all travel on it.
	mux.HandleFunc("GET /ws", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("p")
		if !validPhoneID(id) {
			http.Error(w, "that is not a phone", http.StatusBadRequest)
			return
		}
		conn, err := d.upgrader.Upgrade(w, r)
		if err != nil {
			d.log.Info("handshake failed", "err", err, "addr", r.RemoteAddr)
			// Upgrade and Connection are hop by hop headers, so a proxy that
			// forwarded this as ordinary HTTP took them off on the way. From
			// the page that looks exactly like the server being down, and the
			// page itself loads perfectly, so say what it actually is.
			if r.Header.Get("Upgrade") == "" {
				d.log.Error("the upgrade headers did not arrive, which is a proxy " +
					"forwarding this as plain http: the socket is /ws, so a vhost " +
					"with ProxyPass /ws/ matches nothing and falls through to the " +
					"catch-all")
			}
			return
		}
		d.phones.Serve(id, phone.OverWebSocket(conn), browserAddr(r))
	})

	// What is actually running here. One curl, and no more guessing at whether
	// a deploy took.
	mux.HandleFunc("GET /api/version", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]any{
			"build":    d.build,
			"revision": revision(),
			"push":     d.ringer != nil,
		})
	})

	mux.HandleFunc("GET /api/stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		out := map[string]any{"phones": d.phones.Snapshot()}
		if d.ringer != nil {
			phones, subs := d.ringer.Store().Count()
			out["push"] = map[string]int{"phones": phones, "subscriptions": subs}
		}
		if d.board != nil {
			out["switchboard"] = d.board.stats()
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(out)
	})

	// Notifications, so a telephone can ring a page that is asleep or shut.
	// The phone id is the credential here: knowing it is what entitles you to
	// be told about that telephone, and it never leaves the browser except to
	// come here.
	if d.ringer != nil {
		// The application server key. A browser has to hand this to
		// PushManager.subscribe, and so does the service worker when the
		// browser rotates a subscription behind its back.
		mux.HandleFunc("GET /api/push/key", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(map[string]string{"key": d.ringer.PublicKey()})
		})

		mux.HandleFunc("POST /api/push/subscribe", func(w http.ResponseWriter, r *http.Request) {
			if !sameOrigin(r) {
				http.Error(w, "wrong origin", http.StatusForbidden)
				return
			}
			var body struct {
				Phone string            `json:"phone"`
				Sub   push.Subscription `json:"subscription"`
			}
			if err := readJSON(w, r, &body); err != nil {
				http.Error(w, "that is not a subscription", http.StatusBadRequest)
				return
			}
			if !validPhoneID(body.Phone) {
				http.NotFound(w, r)
				return
			}
			if err := body.Sub.Valid(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			body.Sub.Origin = siteOrigin(r)
			d.ringer.Store().Add(body.Phone, body.Sub)
			d.log.Info("push: a browser subscribed")
			w.WriteHeader(http.StatusNoContent)
		})

		// The one tap that says why a telephone is silent. It goes all the way
		// out to the push service and waits for the answer, which is nearly
		// always a sentence explaining itself, and hands that back rather than
		// leaving somebody to wait for a real call to find out.
		mux.HandleFunc("POST /api/push/test", func(w http.ResponseWriter, r *http.Request) {
			if !sameOrigin(r) {
				http.Error(w, "wrong origin", http.StatusForbidden)
				return
			}
			var body struct {
				Phone string `json:"phone"`
			}
			if err := readJSON(w, r, &body); err != nil || !validPhoneID(body.Phone) {
				http.NotFound(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			tried := d.ringer.Test(ctx, body.Phone)
			d.log.Info("push: a browser asked for a test", "sent", len(tried))
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			json.NewEncoder(w).Encode(map[string]any{"tried": tried})
		})

		mux.HandleFunc("POST /api/push/unsubscribe", func(w http.ResponseWriter, r *http.Request) {
			if !sameOrigin(r) {
				http.Error(w, "wrong origin", http.StatusForbidden)
				return
			}
			var body struct {
				Phone    string `json:"phone"`
				Endpoint string `json:"endpoint"`
			}
			if err := readJSON(w, r, &body); err != nil {
				http.Error(w, "that is not an endpoint", http.StatusBadRequest)
				return
			}
			if !validPhoneID(body.Phone) {
				http.NotFound(w, r)
				return
			}
			d.ringer.Store().Remove(body.Phone, body.Endpoint)
			w.WriteHeader(http.StatusNoContent)
		})
	}

	return mux
}

// readJSON decodes a small request body and nothing larger. A subscription is
// about half a kilobyte; anything past four is not one.
func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(v)
}
