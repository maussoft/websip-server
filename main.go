// Command websip-server serves a messenger and is the server behind it: calls,
// chat and files between people who have an account here, and calls to the
// telephone network for whoever brings a SIP account.
//
// A client has one WebSocket to this process, with another for each file. The
// server passes audio on and never decodes it, so it needs no cgo and no
// dependencies outside the standard library. PROTOCOL.md is what it speaks.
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

	"github.com/mevdschee/websip-server/internal/core"
	"github.com/mevdschee/websip-server/internal/outside"
	"github.com/mevdschee/websip-server/internal/push"
	"github.com/mevdschee/websip-server/internal/state"
	"github.com/mevdschee/websip-server/internal/ws"
)

// maxControl is the largest message taken on the WebSocket.
const maxControl = 32 << 10

//go:embed web
var embeddedWeb embed.FS

// validDevice checks the identifier a browser gives itself.
//
// It is generated in the browser and kept in its local storage. It is opaque
// here, so only its shape matters: enough of it to be unguessable, because
// anyone who has it can arrange the notifications of that device, and short
// enough not to be a place to put anything else.
func validDevice(id string) bool {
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
	maxSubscribed := flag.Int("max-subscribed", 10000, "how many devices to remember notification subscriptions for; this one is fed by unauthenticated posts, so it is bounded")
	serverID := flag.String("server-id", "100", "three digits that tell this server from others, which every number given out here begins with; choose it before there are accounts and do not change it")
	serverList := flag.String("server-list", "", "comma separated servers to federate with, each as id=host, such as 101=chat.example.com; they are checked and not used yet")
	maxAccounts := flag.Int("max-accounts", 1000, "how many accounts there may be in total, 0 for no limit")
	mintRate := flag.Int("mint-rate", 10, "how many accounts one network address may make per minute")
	bitrate := flag.Int("bitrate", 16000, "Opus bitrate in bits per second")
	frameMs := flag.Int("frame-ms", 20, "Opus frame duration in milliseconds")
	sipPorts := flag.String("sip-rtp", "40000-40200", "UDP port range for the audio of outside lines")
	sipHost := flag.String("sip-host", "", "public address to advertise to a SIP provider, when it cannot be worked out")
	ringFor := flag.Duration("ring", 30*time.Second, "how long a call rings before nobody answered it, which has to leave a notified device time to wake up")
	pushEnabled := flag.Bool("push", true, "let a browser subscribe to be notified of calls and messages")
	pushKey := flag.String("push-key", defaultKeyPath(), "file holding the VAPID keypair, generated on first use")
	pushSubject := flag.String("push-subject", "", "contact address for the VAPID token, a mailto: or https: url; empty uses the site the browser subscribed on")
	pushLocal := flag.Bool("push-local", false, "allow push endpoints on private addresses, for a push service on a test bench")
	outsideLines := flag.Bool("outside", true, "let people attach a SIP account of their own to their account, to call the telephone network")
	outsideLocal := flag.Bool("outside-local", false, "allow such an account on a private address, for a PBX on your own network")
	fileRate := flag.Int("file-rate", 1000, "how fast each file is passed on at most, in kbit/s, so that files leave room for calls; 0 for no limit")
	maxFile := flag.Int64("max-file", 1024, "largest file people may send each other, in megabytes, 0 for none")
	maxGroupFile := flag.Int64("max-group-file", 100, "largest file people may send to a group, in megabytes, 0 for none")
	resendKey := flag.String("resend-key", "", "key for the Resend API, to mail codes with; without one nobody can log in on a new device; only in the -config file")
	mailFrom := flag.String("mail-from", "", "address the codes are sent from, such as \"websip <no-reply@example.com>\"")
	if err := parseSettings(flag.CommandLine, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "websip-server:", err)
		os.Exit(2)
	}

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

	if !core.ValidServer(*serverID) {
		log.Error("bad -server-id, want three digits that do not begin with a zero", "id", *serverID)
		os.Exit(1)
	}
	servers, err := parseServers(*serverList)
	if err != nil {
		log.Error("bad -server-list", "err", err)
		os.Exit(1)
	}
	if len(servers) > 0 {
		log.Warn("there are servers to federate with in the settings, and that does not work yet", "servers", len(servers))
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
			maxDevices: *maxSubscribed,
			ttl:        *ringFor,
		}, log)
	}

	// Where the accounts are kept. They exist nowhere else, so it is not a
	// setting whether to.
	stateFile := state.Open(defaultStatePath(), log)
	saved, err := stateFile.Load()
	if err != nil {
		// The accounts exist nowhere but in this file, so it is not for this
		// program to decide to go on without it.
		log.Error("cannot read the state, so nothing was touched; put back a copy that can be read, "+
			"or move the file away to start with no accounts",
			"path", stateFile.Path(), "err", err)
		os.Exit(1)
	}

	var keeper *state.Keeper
	people := core.NewAccounts(*serverID, *maxAccounts, func() error { return keeper.Write() })
	if err := restoreCore(saved.Core, people, ringer); err != nil {
		log.Error("cannot use the accounts in the state, so nothing was touched",
			"path", stateFile.Path(), "err", err)
		os.Exit(1)
	}
	// A typed nil in an interface is not nil, and would be called.
	var notifier core.Notifier
	if ringer != nil {
		notifier = ringer
	}
	mailer, err := newMailer(*resendKey, *mailFrom, *dev, log)
	if err != nil {
		log.Error("cannot send mail with these settings", "err", err)
		os.Exit(1)
	}
	coreAudio := core.Audio{FrameMs: *frameMs, Bitrate: *bitrate}
	var provider *outside.Lines
	var lines core.Lines
	if *outsideLines {
		provider = outside.New(outside.Config{
			RTPLow: low, RTPHigh: high, PublicHost: *sipHost, AllowLocal: *outsideLocal, Audio: coreAudio,
		})
		lines = provider
	}
	hub := core.NewHub(core.Config{
		Accounts: people, Notifier: notifier, Mailer: mailer, Lines: lines,
		Audio: coreAudio, MaxFile: *maxFile << 20, MaxGroupFile: *maxGroupFile << 20, FileRate: *fileRate * 1000,
		CreatePerMinute: *mintRate, RingFor: *ringFor, Log: log,
	})

	// An outside line stays registered while its owner is away only because a
	// notification can bring them back, so when the last subscription goes the
	// reason to hold it goes as well.
	if ringer != nil {
		ringer.Store().WhenEmpty(func(string) { hub.CloseIdleLines() })
	}

	keeper = state.NewKeeper(stateFile, func() (state.Contents, error) {
		raw, err := saveCore(people, ringer)
		return state.Contents{Core: raw}, err
	}, state.Every, log)
	// Write once now rather than leaving the first attempt five minutes away:
	// a directory this cannot write to should be a line in the log at startup,
	// not a surprise after the next reboot.
	if err := keeper.Write(); err != nil {
		log.Error("cannot write the state file, so nobody can be given an account",
			"path", stateFile.Path(), "err", err)
		log.Error("give the service somewhere to write it, with StateDirectory= in the " +
			"systemd unit, or run it from a directory it owns")
	}
	hub.OpenLines()
	log.Info("keeping state", "path", stateFile.Path(), "every", state.Every)

	upgrader := &ws.Upgrader{
		// The largest there is to say is a message of 4000 bytes with all of it
		// escaped, or a list of a thousand contacts. 32 KiB has room for both
		// and still refuses anything that looks like an attack.
		MaxMessageSize: maxControl,
		ReadTimeout:    30 * time.Second,
		WriteTimeout:   10 * time.Second,
	}

	files := fileUpgrader()

	build := buildStamp(webFS)
	log.Info("serving web assets", "build", build, "revision", revision())

	mux := routes(serverDeps{
		hub:      hub,
		upgrader: upgrader,
		files:    files,
		webFS:    webFS,
		ringer:   ringer,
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
	// The state first, and then the lines: a provider that is not told that a
	// line is gone keeps sending calls to a process that is not there.
	keeper.Stop()
	hub.Close()
	if provider != nil {
		provider.Wait(3 * time.Second)
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

// fileUpgrader is for the connections that files go over. A piece may take long
// on a slow network, and that is no reason to give up on it.
func fileUpgrader() *ws.Upgrader {
	return &ws.Upgrader{MaxMessageSize: 64 << 10, ReadTimeout: time.Minute, WriteTimeout: time.Minute}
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
	hub      *core.Hub
	upgrader *ws.Upgrader
	files    *ws.Upgrader
	webFS    fs.FS
	ringer   *push.Ringer
	build    string
	log      *slog.Logger
}

// pushConfig is what the notifications need to get going.
type pushConfig struct {
	path       string
	subject    string
	allowLocal bool
	maxDevices int
	ttl        time.Duration
}

// newRinger builds the notification sender, or says why there will not be one.
//
// The keypair is this server's own identity to the push services, and every
// subscription a browser has made is bound to it, so it is generated once and
// then kept. Not being able to keep it is not a reason to refuse to run: the
// calls are the service and this is an extra on top of it, so a key that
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
	return push.NewRinger(sender, push.NewStore(cfg.maxDevices, 8), cfg.ttl, log)
}

// defaultKeyPath is where the push keypair lives when nobody says otherwise.
// systemd hands a service a directory of its own to keep state in, so a unit
// only has to name it with StateDirectory= and this finds it; anywhere else
// the key lands in the working directory.
func defaultKeyPath() string {
	return filepath.Join(stateDir(), "vapid.key")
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

// routes wires the three things this server does: serve the page, be the server
// behind it, and report what it is carrying.
func routes(d serverDeps) *http.ServeMux {
	mux := http.NewServeMux()

	// Everything not matched below is the page or something it needs. An
	// embedded file has no date, so a browser cannot ask whether there is a
	// newer one. A page with the scripts of another version is worse than
	// fetching them again, and a service worker from a deploy ago would go on
	// announcing calls the old way.
	assets := http.FileServer(http.FS(d.webFS))
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		assets.ServeHTTP(w, r)
	})

	// The one socket. Everything but files travels on it.
	mux.HandleFunc("GET /ws", func(w http.ResponseWriter, r *http.Request) {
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
		d.hub.Serve(socket{conn}, browserAddr(r))
	})

	// One side of a file on its way to somebody. It has a connection of its own
	// so that it cannot hold up a call.
	mux.HandleFunc("GET /file", func(w http.ResponseWriter, r *http.Request) {
		conn, err := d.files.Upgrade(w, r)
		if err != nil {
			return
		}
		d.hub.ServeFile(socket{conn})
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
		out := map[string]any{"core": d.hub.Stats()}
		if d.ringer != nil {
			devices, subs := d.ringer.Store().Count()
			out["push"] = map[string]int{"devices": devices, "subscriptions": subs}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(out)
	})

	// Notifications, so a call can reach a page that is asleep or shut. The
	// device id is the credential here: knowing it is what entitles you to be
	// told about that device, and it never leaves the browser except to come
	// here.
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
				Device string            `json:"device"`
				Sub    push.Subscription `json:"subscription"`
			}
			if err := readJSON(w, r, &body); err != nil {
				http.Error(w, "that is not a subscription", http.StatusBadRequest)
				return
			}
			if !validDevice(body.Device) {
				http.NotFound(w, r)
				return
			}
			if err := body.Sub.Valid(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			body.Sub.Origin = siteOrigin(r)
			d.ringer.Store().Add(body.Device, body.Sub)
			d.log.Info("push: a browser subscribed")
			w.WriteHeader(http.StatusNoContent)
		})

		// The one tap that says why a device is silent. It goes all the way
		// out to the push service and waits for the answer, which is nearly
		// always a sentence explaining itself, and hands that back rather than
		// leaving somebody to wait for a real call to find out.
		mux.HandleFunc("POST /api/push/test", func(w http.ResponseWriter, r *http.Request) {
			if !sameOrigin(r) {
				http.Error(w, "wrong origin", http.StatusForbidden)
				return
			}
			var body struct {
				Device string `json:"device"`
			}
			if err := readJSON(w, r, &body); err != nil || !validDevice(body.Device) {
				http.NotFound(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			tried := d.ringer.Test(ctx, body.Device)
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
				Device   string `json:"device"`
				Endpoint string `json:"endpoint"`
			}
			if err := readJSON(w, r, &body); err != nil {
				http.Error(w, "that is not an endpoint", http.StatusBadRequest)
				return
			}
			if !validDevice(body.Device) {
				http.NotFound(w, r)
				return
			}
			d.ringer.Store().Remove(body.Device, body.Endpoint)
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
