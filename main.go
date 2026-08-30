// Command websocket-audio-server serves a two party audio call over a
// WebSocket. Opening /new mints a random call URL; share that URL with the one
// other party and the two browsers stream Opus to each other through this
// process. The server relays packets, it never decodes them, so it needs no
// cgo and no dependencies outside the standard library.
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

	"github.com/mevdschee/websocket-audio-server/internal/hub"
	"github.com/mevdschee/websocket-audio-server/internal/phone"
	"github.com/mevdschee/websocket-audio-server/internal/push"
	"github.com/mevdschee/websocket-audio-server/internal/ws"
)

//go:embed web
var embeddedWeb embed.FS

// idAlphabet leaves out characters that are easy to misread when a call URL is
// dictated over the phone: i, l, o, 0 and 1.
const idAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"

const (
	idGroups   = 3
	idGroupLen = 4
)

// newRoomID returns an id like "k7f3-9q2m-x4bt", roughly 59 bits of entropy.
func newRoomID() string {
	n := idGroups * idGroupLen
	out := make([]byte, 0, n+idGroups-1)
	buf := make([]byte, 1)
	for i := 0; i < n; i++ {
		if i > 0 && i%idGroupLen == 0 {
			out = append(out, '-')
		}
		// Rejection sampling keeps every character equally likely.
		for {
			if _, err := rand.Read(buf); err != nil {
				panic("no entropy available: " + err.Error())
			}
			if int(buf[0]) < 256-256%len(idAlphabet) {
				out = append(out, idAlphabet[int(buf[0])%len(idAlphabet)])
				break
			}
		}
	}
	return string(out)
}

// validToken checks the reconnect token a browser supplies to identify itself
// across a change of network. It is opaque to the server, so only its shape
// matters: enough to be unguessable, short enough not to be a place to put
// anything else.
func validToken(t string) bool {
	if len(t) < 8 || len(t) > 64 {
		return false
	}
	for i := 0; i < len(t); i++ {
		c := t[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			continue
		}
		return false
	}
	return true
}

// validRoomID checks the shape of an id from a URL before it reaches the hub.
func validRoomID(id string) bool {
	if len(id) != idGroups*idGroupLen+idGroups-1 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if (i+1)%(idGroupLen+1) == 0 {
			if id[i] != '-' {
				return false
			}
			continue
		}
		if !strings.ContainsRune(idAlphabet, rune(id[i])) {
			return false
		}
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
	maxRooms := flag.Int("max-rooms", 1024, "maximum concurrent calls, 0 for unlimited")
	bitrate := flag.Int("bitrate", 24000, "Opus bitrate in bits per second")
	frameMs := flag.Int("frame-ms", 20, "Opus frame duration in milliseconds")
	sipEnabled := flag.Bool("sip", true, "let a browser register this server as a SIP phone")
	sipPorts := flag.String("sip-rtp", "40000-40200", "UDP port range for call audio")
	sipHost := flag.String("sip-host", "", "public address to advertise to the SIP server, when it cannot be worked out")
	sipPark := flag.Duration("sip-park", 24*time.Hour, "how long to keep a telephone line registered after its page closes, so a call can still wake it")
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

	h := hub.New(hub.Config{
		Audio: hub.AudioConfig{
			SampleRate: 48000,
			Channels:   1,
			FrameMs:    *frameMs,
			Bitrate:    *bitrate,
		},
		MaxRooms:     *maxRooms,
		PingInterval: 10 * time.Second,
		Logger:       log,
	})

	var ringer *push.Ringer
	if *pushEnabled {
		ringer = newRinger(pushConfig{
			path:       *pushKey,
			subject:    *pushSubject,
			allowLocal: *pushLocal,
			maxRooms:   *maxRooms,
			ttl:        *sipRing,
		}, log)
	}
	// A call between two browsers has to reach a party whose page is shut just
	// as a telephone call does, and the hub is where that call is placed.
	if ringer != nil {
		h.SetRinger(ringer)
	}

	// The telephone line. Nothing registers anywhere until a browser hands
	// over an account, so this only builds the machinery that would.
	var lines *phone.Manager
	if *sipEnabled {
		low, high, err := parsePortRange(*sipPorts)
		if err != nil {
			log.Error("bad -sip-rtp range", "err", err)
			os.Exit(1)
		}
		// A typed nil in an interface is not nil, and a line that thinks it
		// has somewhere to push would ring nobody, forever.
		var pusher phone.Pusher
		if ringer != nil {
			pusher = ringer
		}
		lines = phone.New(h, phone.Config{
			RTPLow:     low,
			RTPHigh:    high,
			PublicHost: *sipHost,
			FrameMs:    *frameMs,
			Bitrate:    *bitrate,
			Park:       *sipPark,
			RingWait:   *sipRing,
			Pusher:     pusher,
			Logger:     log,
		})
		h.SetLines(lines)
		log.Info("sip enabled", "rtp_ports", *sipPorts, "park", *sipPark)
	}

	upgrader := &ws.Upgrader{
		// An Opus packet at these settings is well under 200 bytes; 8 KiB is
		// generous and still refuses anything that looks like an attack.
		MaxMessageSize: 8 << 10,
		ReadTimeout:    30 * time.Second,
		WriteTimeout:   10 * time.Second,
	}

	callPage, err := fs.ReadFile(webFS, "call.html")
	if err != nil && !*dev {
		log.Error("call.html missing from assets", "err", err)
		os.Exit(1)
	}

	build := buildStamp(webFS)
	log.Info("serving web assets", "build", build, "revision", revision())

	mux := routes(serverDeps{
		hub:      h,
		upgrader: upgrader,
		webFS:    webFS,
		dev:      *dev,
		callPage: callPage,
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
		log.Info("listening", "addr", *addr, "url", scheme+"://localhost"+*addr+"/new")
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
	// Unregister first. A registrar that is not told keeps sending calls at a
	// process that has gone, and the caller hears nothing at all.
	if lines != nil {
		lines.Shutdown()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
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

// selfSignedCert mints a certificate for the given names so a call can be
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
		Subject:               pkix.Name{Organization: []string{"websocket-audio-server"}},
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
	hub      *hub.Hub
	upgrader *ws.Upgrader
	webFS    fs.FS
	dev      bool
	callPage []byte
	ringer   *push.Ringer
	build    string
	log      *slog.Logger
}

// pushConfig is what the notifications need to get going.
type pushConfig struct {
	path       string
	subject    string
	allowLocal bool
	maxRooms   int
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
	return push.NewRinger(sender, push.NewStore(cfg.maxRooms, 8), cfg.ttl, log)
}

// defaultKeyPath is where the push keypair lives when nobody says otherwise.
// systemd hands a service a directory of its own to keep state in, so a unit
// only has to name it with StateDirectory= and this finds it; anywhere else
// the key lands in the working directory.
func defaultKeyPath() string {
	dir := os.Getenv("STATE_DIRECTORY")
	if dir == "" {
		return "vapid.key"
	}
	// systemd allows a list of them, and the first is the one that is ours.
	if i := strings.IndexByte(dir, ':'); i >= 0 {
		dir = dir[:i]
	}
	return filepath.Join(dir, "vapid.key")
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

// mintedParam marks a call URL this server has just handed out, as against one
// somebody was given by the person they are calling.
//
// Which call belongs to this browser is kept in the browser, beside the
// telephone account, so the server cannot look it up and does not try. What it
// can say is which calls it has just minted, and that is the one thing the
// page cannot work out for itself: a fresh call URL and one somebody sent over
// look exactly alike.
const mintedParam = "new"

// minted is where /new sends a browser: a fresh call, carrying whatever the
// request arrived with, and the mark that says the id is this browser's own.
func minted(id string, r *http.Request) string {
	q := r.URL.Query()
	q.Set(mintedParam, "1")
	return "/c/" + id + "?" + q.Encode()
}

// overTLS reports whether the browser is talking https, which behind a proxy
// only the forwarded header can say.
func overTLS(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

// withQuery carries the query string across a redirect. A telephone line can
// be handed to the page in one, and the code that carries it should be able to
// mint a room as well, rather than naming one that everybody who scans it then
// shares.
func withQuery(path string, r *http.Request) string {
	if r.URL.RawQuery == "" {
		return path
	}
	return path + "?" + r.URL.RawQuery
}

// routes wires the four things this server does: mint a call URL, serve the
// call page, carry the audio, and report what it is carrying.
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

	// The bare root is the app being opened. Which call is this browser's own
	// is kept in the browser, so this is a page that reads it and goes there
	// rather than a redirect: the server has nothing to redirect to. It is the
	// whole of that page, so the call is one navigation away.
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		page, err := fs.ReadFile(d.webFS, "start.html")
		if err != nil {
			http.Redirect(w, r, withQuery("/new", r), http.StatusSeeOther)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(page)
	})

	// Asking for a new call, which becomes this browser's own in place of
	// whichever one was.
	mux.HandleFunc("GET /new", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, minted(newRoomID(), r), http.StatusSeeOther)
	})

	// The call page itself. Both parties open the same URL.
	mux.HandleFunc("GET /c/{id}", func(w http.ResponseWriter, r *http.Request) {
		if !validRoomID(r.PathValue("id")) {
			http.NotFound(w, r)
			return
		}
		page := d.callPage
		if d.dev {
			// Reread on every request so edits show up without a restart.
			if b, err := fs.ReadFile(d.webFS, "call.html"); err == nil {
				page = b
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(page)
	})

	// The audio transport.
	mux.HandleFunc("GET /ws/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if !validRoomID(id) {
			http.NotFound(w, r)
			return
		}
		// Identifies the browser rather than the connection, so one that
		// changed network can take its own slot back.
		token := r.URL.Query().Get("s")
		if !validToken(token) {
			token = ""
		}
		conn, err := d.upgrader.Upgrade(w, r)
		if err != nil {
			d.log.Info("handshake failed", "err", err, "addr", r.RemoteAddr)
			return
		}
		d.hub.Serve(id, token, conn)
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
		out := map[string]any{"rooms": d.hub.Snapshot()}
		if d.ringer != nil {
			rooms, subs := d.ringer.Store().Count()
			out["push"] = map[string]int{"rooms": rooms, "subscriptions": subs}
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		enc.Encode(out)
	})

	// Notifications, so a telephone can ring a page that is asleep or shut.
	// The room id is the credential here as it is everywhere else in this
	// program: knowing the call URL is what entitles you to be told about it.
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
				Room string            `json:"room"`
				Sub  push.Subscription `json:"subscription"`
			}
			if err := readJSON(w, r, &body); err != nil {
				http.Error(w, "that is not a subscription", http.StatusBadRequest)
				return
			}
			if !validRoomID(body.Room) {
				http.NotFound(w, r)
				return
			}
			if err := body.Sub.Valid(); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			body.Sub.Origin = siteOrigin(r)
			d.ringer.Store().Add(body.Room, body.Sub)
			d.log.Info("push: a browser subscribed", "room", body.Room)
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
				Room string `json:"room"`
			}
			if err := readJSON(w, r, &body); err != nil || !validRoomID(body.Room) {
				http.NotFound(w, r)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			tried := d.ringer.Test(ctx, body.Room)
			d.log.Info("push: a browser asked for a test", "room", body.Room, "sent", len(tried))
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
				Room     string `json:"room"`
				Endpoint string `json:"endpoint"`
			}
			if err := readJSON(w, r, &body); err != nil {
				http.Error(w, "that is not an endpoint", http.StatusBadRequest)
				return
			}
			if !validRoomID(body.Room) {
				http.NotFound(w, r)
				return
			}
			d.ringer.Store().Remove(body.Room, body.Endpoint)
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
