# websip-server

A telephone in a browser. You give it SIP accounts, written the way baresip
writes them, and this server registers them for you. Calls that arrive ring the
page; the dialer places calls out over whichever line you pick. There is one
address for the app and nothing in it: which telephone this browser is stays in
the browser.

The server is pure Go: standard library only, no dependencies, no cgo. It never
decodes audio and never converts one codec into another. It checks that each
packet is well formed and hands the bytes to the other side untouched.

## Running it

    go run .

Then open http://localhost:8080/. A browser with no account is given one on the
switchboard described below, or you can paste in one of your own.

Microphones and WebCodecs are only available in a secure context. `localhost`
counts; a hostname that happens to resolve to 127.0.0.1 does not, so testing on
a real hostname needs https:

    go run . -addr :8443 -tls -tls-hosts webmail.103mail.com

`-tls` generates a throwaway certificate at startup and prints its SHA-256, for
a test you are willing to click the warning through. With a certificate of your
own, point `-cert` and `-key` at it instead and there is no warning to click.

Useful flags: `-addr`, `-bitrate`, `-frame-ms`, `-max-accounts` (10), and `-dev`
to serve the web assets from disk instead of the copy embedded in the binary.

`-max-phones` is 0, which is no limit. An idle telephone is a socket, a few
hundred bytes and a registration refreshed every few minutes, so the honest
ceiling is the machine's rather than a number chosen in advance. The one thing
still bounded by a number is `-max-subscribed` (10000), which is how many
phones' notification subscriptions are remembered: a phone costs a WebSocket,
which the operating system already limits, but a subscription costs an
unauthenticated POST, which nothing does.

For the telephone: `-sip-rtp` sets the UDP port range call audio runs on
(`40000-40200` by default) and `-sip-host` overrides the address advertised to
the SIP server, for the cases where it cannot be worked out. `-sip-park` is how
long the accounts stay registered after their page has closed (180 days), and
`-sip-ring` how long a call is held ringing while the handset it was pushed at
wakes up (30s).

Half a year is a long time to hold a registration, and it is deliberate: a
telephone that stops taking calls because nobody opened its page for a fortnight
is not a telephone. What keeps the list short is the subscription rather than
the clock. An account with nothing subscribed to wake it is given up the moment
its page closes, and one whose last subscription goes afterwards, because the
notifications were switched off or because the push service says the browser
behind them is gone, is given up then and there rather than waiting out the rest
of the six months. Holding a registration for a telephone that cannot be made to
ring only means callers hearing that it is unavailable, instead of going
wherever the account would otherwise have sent them.

For the notifications: `-push=false` turns them off, `-push-key` says where the
signing keypair lives (`$STATE_DIRECTORY/vapid.key` under systemd, `vapid.key`
otherwise), `-push-subject` sets the contact address put in the signed token,
and `-push-local` allows push endpoints on private addresses, which only a test
bench needs.

`GET /api/stats` reports the telephones this server is holding and what each
one is doing.

## The accounts

An account is one line, and the line is a SIP address:

    "Front desk" <sip:1001:secret@pbx.example.com;transport=tcp>;regint=300

That is baresip's `accounts` file, because it is the one dialect of this that
people already have written down. Paste in the line from a working softphone
and it comes up.

The display name in front of the address is what names the line. It is what
goes out as the caller id on a call you place, it is what the opening screen
calls the account, and it is the "to:" on the notification when a call arrives
on it. An account without one is known by its address instead, `sip:1001@pbx.
example.com`, which is worse to read but never blank.

The whole of it, with everything defaulted:

    <sip:user[:password]@domain[:port][;transport=udp|tcp]>[;parameters]

`domain` is who you are: the SIP domain you register in and the one in From and
To. It is also where the packets go, unless `outbound=` names a proxy to send
through instead. Blank lines are ignored, and so is anything after a `#`.

The parameters this server does something with:

    auth_user=      the digest username, when it differs from the user
    auth_pass=      the password, when you would rather not put it in the URI
    regint=         seconds between registrations; 0 is an outbound only line
    outbound=       a proxy: "sip:proxy.example.net:5080;transport=tcp"
    audio_codecs=   which of opus, pcma and pcmu to offer, in order
    transport=      udp or tcp, in the URI or after it

Everything else baresip understands is ignored, and the account says which
parameters it ignored rather than pretending to have honoured them. Four
things are refused outright, because each of them would otherwise come up
looking fine and then not work: `transport=tls`, a `sips:` address,
`mediaenc=`, and an `audio_codecs=` naming nothing this server can carry.

The accounts are kept in this browser's local storage and sent to the server
over the same socket the call runs on, because the server is the thing that has
to log in. It never logs them, and it writes them to one file so that a restart
does not silence every telephone, which is described below and is worth reading
before putting this anywhere. It gives them up when the page closes, unless
notifications are arranged, in which case the registrations are held so a call
can still be pushed at you.

An account can also arrive in the address, as `#account=` and the line
percent-encoded after it, which is how a portal hands a telephone its line
without anybody pasting one:

    https://ws.belfabriek.app/#account=%22Front%20desk%22%20%3Csip%3A1001%3Asecret%40pbx.example.com%3E

The page takes it in as it opens. The line is added, or it replaces the line
already here for the same `sip:user@host`, switched off or not, so a link sent
again after a password change updates the account rather than adding a second
one. The fragment is cleared from the address bar before anything else
happens. A browser never sends a fragment to the server, so the password stays
out of every access log, and clearing it keeps it out of the history as well.

A line with a `#` in front of it is an account switched off, the same as in
baresip's own accounts file, and the switch on each row of the opening screen
is what puts it there. Off means this telephone is not on that account at all:
it does not ring here and cannot be dialled from here. It is a logout rather
than a mute, and it is per telephone.

### One account, several telephones

An account is registered once, not once per browser. Put the same credentials
on a laptop and a handset and they share one registration, and a call rings
both.

That is not a convenience. Two browsers registering the same account is two
bindings on one address, and plenty of registrars keep only the newest: the
second telephone to start takes the first one's calls, the first goes on
showing a green light, and nothing anywhere says so. The way to be sure that
cannot happen is for there to be one registration to begin with, so the server
holds it and rings everybody on it.

What makes two configurations the same account is the credentials, where they
are used, and the codec preference. The display name is left out, so the laptop
can call it "Laptop" and the handset "Mobile" and they still share; each screen
shows its own name for it, and so does the notification. The codec preference is
in, because it changes what a call actually negotiates, and editing it has to
take effect rather than being ignored in favour of whichever browser got there
first.

The first telephone to answer gets the call. The others stop ringing and are
told why. A registration still carries one call at a time, so a second call
arriving while one is up gets 486 Busy Here however many telephones are on the
account, and a telephone already on a call is passed over rather than rung. The
opening screen says when an account is shared, because somebody who did not
expect to be sharing a line should be able to see that they are.

The registration is given up when the last telephone on it stops using it,
whether by switching it off, deleting the line, or closing and not coming
back.

`-max-accounts` is how many one browser may configure. Ten is the default;
lines past the limit are left out and the page says how many.

## The switchboard

The server has a switchboard of its own, so a browser that arrives with nothing
is given a six digit number and can call any other number here. It answers SIP
on `127.0.0.1:5060` (`-sip`), and the telephones in this process register with
it over the loopback the way they would with any other provider.
`-switchboard=false` leaves it out, for a server that only uses accounts from
elsewhere.

`-domain` is the SIP domain the accounts belong to. Changing it changes who
every account is, so decide it once. `-max-extensions` (1000) is how many
accounts there can be, and `-mint-rate` (10) how many one address may be given
in a minute. An IPv6 /64 counts as one address. Behind a proxy on the same
machine the address comes from the last entry in `X-Forwarded-For`, which
Apache adds by itself; from anywhere else that header is ignored.
`-opus-bitrate` (12000) and `-opus-rate` (8000) are what it asks calls to use.

Its accounts are in `state.json` with everything else, and an account is
written there before it is handed out. Unlike the rest of the state they cannot
be had back by opening the page again, so back that file up, together with
`state.key`. For the same reason a server with a switchboard does not start
when it cannot read the file, rather than starting without anybody's account.

### Coming from websip-accounts

[deploy/SWITCHOVER.md](deploy/SWITCHOVER.md) has the commands for doing this
under systemd, and for going back.

`-import-accounts` names a directory with the `state.json` and `state.key` of a
websip-accounts server, and takes its accounts over the first time it runs.
Stop the old server first, so that the file is complete and the SIP port is
free, and keep `-domain` what it was. The old files are only read. Anything
wrong with them stops the server with nothing changed. Once the accounts are
in, the flag does nothing and can be removed.

A server that finds accounts on its domain that it never handed out does not
start either, since that means this step was skipped.

`-mint` points at a separate websip-accounts server instead, and turns our own
switchboard off, for installations that still run one.

Going back to a build from before the switchboard is safe for the accounts: it
moves the file aside to `state.json.unreadable`, and putting it back under its
own name is enough when coming forward again.

## Surviving a restart

Without help everything above is memory: the accounts, the registrations
standing on them, and the push subscriptions that are the only way to reach a
telephone whose page is shut. A restart drops all three and every telephone
goes quiet until somebody opens the page again. On a machine that gets deployed
to, that is the difference between a telephone and one that works until the
next deploy.

So it is written down, to `state.json` beside the signing key: in the unit's
`StateDirectory` under systemd, in the working directory otherwise. Replaced
atomically, mode 0600, read once at startup, rewritten every five minutes and
once more on the way out. Five minutes is the compromise with a crash: what is
lost is whatever arrived since the last write, and that is a handful of
browsers having to visit again rather than all of them.

It is not a setting. A telephone that stops working when the machine reboots is
not a telephone, and there is no interesting answer to whether that should be
true on one server and not another.

### What is in it, and what protects it

The accounts, which means the SIP passwords. There is no way around that part:
sending a REGISTER means answering a digest challenge, answering one means
having the password, and a server that has to register after a restart with
nobody there to tell it anything has to have kept one.

So the contents are encrypted, AES-256-GCM, with a fresh nonce on every write.
The file on disk begins with a marker and is opaque after it; the account, the
address and the password are nowhere in it in plain sight, and two writes of
the same state do not produce the same bytes.

What that is worth depends entirely on where the key is, and it is worth being
exact about which is which:

    state.key beside it     an opaque blob in a backup, a snapshot, an rsync
                            or a support bundle. Nothing at all against
                            somebody who can read the directory.

    STATE_KEY in the        also covers that, because the key is never on
    environment             this disk. systemd can supply one from a TPM
                            sealed credential.

The first is what happens with no arrangement at all: a key is generated on
first run and written to `state.key`, mode 0600. Set `STATE_KEY` to a base64
32 byte key and that file is neither read nor written.

Being an AEAD it also means a state file somebody has edited is refused rather
than half believed, which a plain file could not tell you.

Lose the key and the state goes with it. That is the point of a key. For
accounts from elsewhere the cost is one visit from each browser; the accounts on
our own switchboard are gone for good.

Without a switchboard, a file this build cannot read, whether because the key
changed or because a later build wrote it, is moved aside to `state.json.unreadable` rather than
written over. Going back to an older binary for an afternoon should not destroy
what the newer one was holding.

What comes back is what would have been there anyway. A phone is restored into
exactly the state a parked one is in: registered, with no page attached, and
counting down the rest of `-sip-park` from when it was last seen. One that has
been gone longer than that is not brought back, because it would not have been
held; a restart is not a reason to give a telephone more time than it had. Nor
is one with nothing subscribed to wake, for the same reason a page closing
gives those up at once: a registration held for a browser that cannot be
notified only means a caller waiting on a telephone that will never ring.

Calls do not survive, and nothing pretends they do. A call is two live sockets
and an RTP session; there is nothing to write down.

There is no database in this. It is a few kilobytes with no queries in it, read
once and rewritten on a timer, by one writer. A file is the right size of
answer, and it keeps the dependency list empty, which is a stronger promise
than merely having no cgo.

## Deploying behind Apache

The whole program is one static binary with the web assets embedded, so a
deploy is a file copy and a restart. Apache terminates TLS and the service
listens on the loopback.

Build for the server's architecture, from this directory:

    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" \
        -o websip-server .

Copy it, the unit and the vhost in `deploy/` to the machine:

    scp websip-server root@ws.belfabriek.app:/usr/local/bin/
    scp deploy/websip-server.service root@ws.belfabriek.app:/etc/systemd/system/
    scp deploy/ws.belfabriek.app.conf root@ws.belfabriek.app:/etc/apache2/sites-available/

Then, on the machine:

    systemctl daemon-reload
    systemctl enable --now websip-server

    a2enmod headers proxy proxy_http proxy_wstunnel rewrite ssl
    a2ensite ws.belfabriek.app
    apache2ctl configtest && systemctl reload apache2

    certbot --apache -d ws.belfabriek.app

Redeploying later is `scp` the new binary and `systemctl restart
websip-server`. Calls in progress drop, because a call is two live
sockets and cannot be written down. The registrations come back by themselves,
out of the state file in the unit's `StateDirectory`, which is also where the
signing key lives: replace that key and every browser that had subscribed goes
quiet until it visits again.

The server needs a writable `StateDirectory`. Without one it does not start, or,
if there is a key but the file cannot be written, it runs and gives nobody an
account.

Without a writable `StateDirectory` the log says `notifications are off: no
usable push key` and the telephone runs on without them, which is the point: an
extra that cannot be set up does not take the calls down with it.

### The one setting that will catch you

`ProxyPreserveHost On`. The server refuses a websocket handshake whose `Origin`
does not match its `Host`, which is what stops another site from opening a
telephone on this one. Proxied without it the server sees `Host: 127.0.0.1:8080`,
no browser Origin can ever match that, and every call fails the handshake with
403 while the page itself loads perfectly. It looks like a bug in the audio and
it is a line in the vhost.

The other one is the socket's path. It is `/ws`, with no trailing slash and a
query string on the end, so a `ProxyPass /ws/` from an older vhost matches
nothing and the page never gets past "connecting".

### Checking it works

    systemctl status websip-server
    curl -sI https://ws.belfabriek.app/ | head -1        # expect 200
    curl -s https://ws.belfabriek.app/api/version        # which build is answering
    curl -s https://ws.belfabriek.app/api/stats          # expect {"phones":[]}
    curl -s https://ws.belfabriek.app/api/push/key       # expect a base64url key
    ls -l /var/lib/private/websip-server/       # state.json, state.key, vapid.key, all 0600

`/api/version` is there because "the deploy did not take" is the first thing
anybody says when a change does not show up, and until there is something to
compare there is no telling a stale binary from a stale browser from a change
that never worked. It fingerprints the web assets this binary is serving, so
one curl says which build is answering, and the page prints the same line into
its own log. An installed app never needs reinstalling to pick a change up: it
is not a bundle, it fetches the page from the server every time it opens. Only
the service worker is kept, and that is what `Cache-Control: no-cache` and the
update on every visit are for.

There is nothing to register anywhere for that key. It is generated on the
machine, it never leaves it, and the push services learn the public half from
the signature on each message. The only thing it needs is somewhere to be
written.

    journalctl -u websip-server -f              # registrations, calls, packet counts

## How it fits together

    browser                          server                    telephone network
    mic -> AudioWorklet                                     RTP <- the far end
        -> AudioEncoder (opus)                    validate framing, relay
        -> WebSocket  ------------>  one socket  ------------>  RTP

    main.go              routing, the one page, TLS
    internal/ws          the WebSocket protocol, RFC 6455, standard library only
    internal/audio       the frame layout, and the only opinion held about bytes
    internal/opus        Opus packet framing, parsed but not decoded
    internal/baresip     the account lines, read
    internal/sip         registering, ringing and dialling, RFC 3261
    internal/sdp         session descriptions, enough of RFC 4566 for one stream
    internal/rtp         the audio of a telephone call, and its keypad tones
    internal/phone       the telephone: a browser, its accounts, and its one call
    internal/push        Web Push, so a call can ring a page nobody has open
    exchange.go          our own switchboard, wired up
    internal/switchboard the registrar and the proxy, with a SIP stack of its own
    internal/users       who has a number on it
    internal/accounts    getting a number for a browser that has none
    web/                 the page
    web/sw.js            the service worker, which is the ring with no page
    web/telephony.js     G.711 and the resampling either side of it
    web/worklets/        capture framing and the jitter buffer

`internal/phone` is where the shape of the program lives. A Manager owns a
Device per browser and a line per account, and the two are separate on purpose:
a line is one registration and may have several Devices on it, which is what
makes a call ring everywhere. A Device carries at most one call, and so does a
line. Several lines and one handset, which is what a desk phone is: a second
call arriving while you are on one gets 486 Busy Here rather than being
silently taken, since a call answered by nobody is worse than a caller who
hears the tone and rings back.

## The wire

One socket carries everything: `/ws?p=<phone>`. Control messages are JSON text
frames and audio is binary frames.

    byte  0     message type, which is also the codec of what follows
    bytes 1-4   sequence number, big endian uint32
    bytes 5..   the payload

    0x01  Opus, 48 kHz
    0x02  G.711 mu-law, 8 kHz
    0x03  G.711 A-law, 8 kHz

The codec is in the message rather than agreed in advance, so either side can
change what it sends without a handshake to get out of step with. It changes
when a call is set up, because the network at the far end chooses.

The sequence number is what places a frame, and both ends read it rather than
trusting the order things turned up in. The page counts the gaps to know a
frame is missing, so the buffer can ramp the seam down to zero and back rather
than click through it. The server steps the outgoing RTP clock across the same
gaps, because audio that never arrived is still time that passed, and a call
that quietly leaves it out is one the far end hears running ahead of the
talker. Either end drops a frame that arrives after its successor, there being
nowhere left to put one. None of this happens over a WebSocket, which delivers
every frame in order or nothing ever again. It is here because the frame layout
has always left room for a transport that does not.

The browser sends `accounts` (the whole configuration text, as typed), `dial`,
`answer`, `hangup`, `digits` and `mute`. Switching an account off is an edit to
the configuration rather than a message of its own, because the configuration
is the one place that says what this telephone has on it. The server sends `hello`, then
`accounts` whenever any of them changes state, `call` whenever the call does,
`sip` for each line of the SIP log, and `note` for a sentence that belongs on
the screen. There is no state in the page that the server does not own: the
call belongs to the telephone network, and this end only asks.

The `p` parameter is which telephone this browser is. It is generated in the
browser, kept in its local storage, and never appears in the address bar, so
there is nothing to share, bookmark, or read over somebody's shoulder. The
server takes it as the name of a phone and as the only credential for one,
which is why it is 128 bits rather than a counter: anyone who has it can make
that telephone ring. Opening the same telephone in a second tab takes it over
rather than running two of them, because there is one set of registrations
behind it, and the tab that loses is told why.

A socket that drops does not end the call. The page puts everything down when
one dies, because from where it sits a dead socket and a dead call look the
same, but the server does not: it goes on holding the call until it finds out
for itself, which takes a write deadline or a read timeout. A handset that
changes network usually reconnects well inside that, and is handed its
telephone and the call it was on as it comes in. It opens the microphone again
and carries on, which is the difference between walking out of the door and
having to ring back. What it sends after that is numbered from the start, and
the new socket is what says so: ten seconds into a call, a stream that begins
again is indistinguishable from a frame that arrived late, and only one of them
should be thrown away.

## The screens

### Where it starts

Opening the app puts the accounts in front of you, with a light on each: green
for registered, or for an outbound only line whose transport is up; amber while
it is registering; red for one the registrar refused and for a line that could
not be read at all; grey for one switched off here. Under the name is the
address and the server it is talking to, and under that, when there is one, the
reason. Beside it is the switch that takes this telephone on and off the
account.

That screen is also the click a browser insists on before a page may make a
sound, which is what the one button at the bottom of it is for. Ignoring it
costs ringing and nothing else: the accounts register behind it either way, and
they are on the screen before anybody touches it.

Tapping an account opens the configuration with the caret on that line. A
wrong password is the commonest thing to get wrong here, and the row itself is
where the registrar's own words go: the state and, under it, the reason.

### The dialer

All of it is on the page at once: the level meters for both directions, the
figures, the line to call from, the number, the keypad, and the keys. The green
key places the call and answers one; it turns into a red key that hangs up. Beside it are mute and an output picker. A timer runs while the call
is up, and the status line along the foot says where the call stands.

With more than one line up there is a picker above the number saying which one
the call goes out on. With one line there is nothing to pick, so there is no
picker: a control with a single choice in it is a control in the way.

Building the audio graph inside the click that dials or answers is also what
keeps the autoplay policy out of the way. A page that already holds a
microphone stream may start audio without asking for a further gesture.

### The keypad

The keypad stands on the phone, under the number it is typing into, rather than
opening on top of anything. It dials out over the line the picker names, and
once a call is up the same keys send the tones an IVR asks for. The green key
is what places the call, so the pad has no call button of its own. On a desktop
the number keys work straight from the keyboard, backspace deletes, and enter
dials.

Both of those need a line, so with none up every key that puts a digit anywhere
is dead.

### Ringing

A call arriving rings the double ring; a call going out gets ringback until the
far end answers. Both are 425 Hz, the European tone, synthesised with an
oscillator whose cadence is shaped on the audio clock, so there are no sound
files to ship. When a call ends anywhere but at this handset you get the busy
tone for three seconds, half a second on and half a second off, which is an
explanation rather than a punishment: the line has to be free again quickly
because the other party may well be calling straight back.

The ring is the hard part. A browser will not let a page nobody has touched
make a sound, and no API asks for an exemption. There is one door: a site
holding the microphone permission is trusted to play audio, and a phone page
holds it as soon as it has placed one call. So the page tries to arm the ringer
at load and reports which case it is in: armed, or waiting for the microphone
grant, the site's autoplay permission, or a click. A flashing tab title runs
alongside it, because it needs no permission at all and a tab that is not on
screen may not be heard even when the page is allowed to ring. None of this
reaches a page that is not open at all, which is what the notifications below
are for.

### The log

There is no log on the page. What a person needs in the ordinary case is on the
accounts screen, which says what every line is doing and why, and a console
pane that is only ever read once a year is a console pane in the way for the
rest of it.

Add `?debug=1` to the URL and it appears, on the document background behind the
phone, which on a desktop is where all the free room is. It is one log and it
has everything in it: the feature probes, the codec configuration, the audio
graph, every call event, a traffic line every five seconds, and every SIP
message every account sent and received, in full, tagged with the account it
belongs to.

One log rather than one per account and rather than a pane of its own, because
what this gets read for is nearly always a question about order: the
registration that failed just as the call came in, the account that took the
call the other one was expected to. An order only exists if it is all in one
place.

### The three figures

Latency, the jitter buffer depth, and the share of the far end's audio that
never reached the ear.

The latency is mouth to ear: everything between somebody speaking and somebody
hearing it that this program has a hand in.

There is no round trip. A telephone call has no second browser to bounce a
timestamp off, and the network on the far side of the SIP server is not this
program's to measure. What is left is what happens here, which is the part that
can actually be acted on: the buffer, the frame gathered before encoding can
start, and the output latency the audio context reports.

Latency in a design like this tends to creep upward, and the jitter buffer is
where it collects. Two clocks are never identical: if the far end runs a few
parts per million fast the buffer grows, and every stall that empties it adds
another prebuffer's worth on the way back up. A buffer that can only grow turns
a call into a ratchet. This one sheds a frame when it is holding more than it
needs, picking the quietest frame queued so the seam lands in a pause. The
browser drops rather than letting a backed up socket bank audio it will deliver
late.

The third figure counts all of that together: packets missing from the sequence,
frames shed to give delay back, and frames dropped for arriving far too late.
They are one number because they are one experience. Every one of them ends the
same way: two pieces of audio that were never next to each other get played
back to back, and the step between them is what a click is. The missing audio
cannot be put back, but the seam can be left at zero and come back from zero,
so the buffer ramps a couple of milliseconds either side of a shed, of a gap in
the sequence numbers, and of the silence it falls into when it runs dry. Two
milliseconds is a couple of cycles of the lowest pitch a voice reaches: short
enough that none of the speech is audibly missing, long enough that the edge
is.

### Which speaker a handset uses

A call in a browser comes out of the loudspeaker, and on a telephone held
against an ear that is the wrong one. There is no API for the earpiece and
there is not going to be one: the routing belongs to the operating system,
which knows about the proximity sensor, the headphones, the car and the watch,
and a web page knows none of that. `setSinkId` picks between devices the
browser is willing to name, and on a handset the earpiece is not among them.

What a page can say is what it is doing. The Audio Session API takes that:
`navigator.audioSession.type = "play-and-record"` is a call rather than
something playing, and a system told so routes it the way it routes every other
call on the device, earpiece included. This sets it before asking for the
microphone and gives it back on hanging up.

Safari has it from 17. Chrome does not, on any platform, so a call there comes
out of the loudspeaker and nothing in the page can change that. The boot log
says which case you are in. It costs four lines to be ready for that to change,
and there is no second approach to fall back on.

### About the output button

`setSinkId` chooses an output *device*, and the button uses whichever form the
browser has: `AudioContext.setSinkId` where it exists, otherwise the audio is
routed through a media element and `HTMLMediaElement.setSinkId` picks the
device. Where neither exists the button is disabled.

## Being rung with the page closed

A telephone that only rings while its page is open is not much of a telephone,
so notifications are not a setting: the page arranges them on every visit and
there is nothing to find and nothing to tick. They need no account anywhere.
The browser subscribes with its own vendor's push service and hands back an
endpoint and two keys; the server posts to that endpoint a message encrypted to
those keys and signed with a keypair it generated for itself. Chrome's endpoint
is at Google, Firefox's at Mozilla and Safari's at Apple, and none of the three
is signed up with, configured, or able to read a word of what it carries. Since
iOS 16.4 that includes iPhones, for a page that has been added to the home
screen.

It is four short RFCs and no dependency: 8030 for the protocol, 8188 for the
content encoding, 8291 for the key agreement that feeds it, and 8292 for the
signature that says who sent it. `crypto/ecdh`, `crypto/ecdsa`, `crypto/aes`
and thirty lines of HKDF over `crypto/hmac` cover all of it. The examples in
8188 and 8291 are in the tests, byte for byte.

The notification is three lines:

    Incoming phone call
    from: Jan Jansen (0612345678)
    to: Front desk

The last of those is the account the call arrived on. With one line it is a
detail; with several it is half of what somebody needs before they decide
whether to answer, and on a handset the notification is often all they will
see. The caller id goes out once, when the call starts ringing, and a handset
that arrives in the middle of the ringing was not there to hear it, so it is
kept and put in front of the page that comes back.

The keypair is the server's whole identity to those push services. It is
generated on first run and written to `vapid.key`, mode 0600, because every
subscription a browser has made is bound to the public half. Generate a new one
and every handset that had subscribed goes quiet. The page notices, at least:
it compares the key it subscribed with against the one the server is offering
and subscribes again when they differ, so a lost key costs a visit rather than
being permanent.

Behind that sits the other half of it, which is that the accounts now outlive
the page. When the browser goes the registrations are kept standing for
`-sip-park`, so calls still arrive. The notification goes out, the caller hears
ringback for `-sip-ring` while a telephone in somebody's pocket lights up, and
tapping the notification opens the app, at which point the page takes its
accounts back and finds the call still ringing. If nobody comes the caller is
told so with a 480 rather than left listening to a phone that is never going to
be picked up.

A telephone nobody has subscribed to gives its accounts up the moment the page
closes. Holding a registration open in order to ring a page that will never
open is worse than useless, because the caller waits on it. The same goes for
one whose subscriptions run out after it has been parked, which is what
switching the notifications off does, and what a push service saying the
browser is gone does the next time a call tries to reach it.

The push goes out even when the page is open, and the worker always shows it.
On a handset a page that is not the thing on screen is asleep within seconds
and cannot make a sound, so the notification is the only thing that reaches
anybody.

There was a check that skipped it when a window looked like somebody was
watching, on the grounds that such a page rings for itself. A service worker
cannot tell. A backgrounded app on Android goes on reporting itself focused and
visible from a snapshot taken while it still was, so the check fired on exactly
the calls it existed to let through and the telephone stayed quiet in a pocket.
Reading that state two different ways was wrong the same way both times, and
the trade was never even to begin with: a notification for a call already on
screen costs a glance, and the other way costs the call. So it always shows,
and the page takes it down again the moment the call stops ringing, which the
page knows for certain rather than having to infer.

The one part that is not the page's to decide is the browser's permission,
which only a person can give and only in answer to a touch. So it is asked for
at the first touch of the page, on the same gesture that arms the ringer, and
the answer is reported rather than remembered: a prompt that was dismissed is
asked again next visit rather than quietly standing as a no. A permission that
was taken away tells the server to stop holding accounts on this browser's
behalf, because a subscription that can never show anything is a telephone left
off the hook.

The warning on the dialer is also a button, and tapping it sends a test
notification. That is the first thing to reach for when a telephone is silent:
it goes all the way out to the push service, waits for the answer, and puts
that answer in the log at `?debug=1`, because a refused signature, a
subscription the browser has dropped and nothing subscribed at all read very
differently from each other and none of them can be told apart by waiting for
somebody to call. It shows
its notification whatever is on screen at the time, because whether one appears
at all is the question being asked. The server logs the same thing, so
`journalctl -u websip-server` says it too.

The test lives on the warning rather than on a screen of its own because it is
only worth reaching for when something is already wrong, and the warning is
what says that something is.

Nothing here can stop a phone killing the app, and nothing needs to: that is
what the push service is for, and the notification arrives whether the app is
running, suspended or gone. What does need saying is the case where it will
not, so an account that expects calls with no notifications behind it puts a
warning on the page itself rather than letting the first missed call be the
news.

The worker is served with `Cache-Control: no-cache` and the page asks for an
update on every visit. A browser goes on running the worker it already has
until it fetches a different one, and it only looks when it is not told to use
the cache; an app resumed from the switcher rather than opened may never
navigate at all. Without both of those a handset can run a worker from a deploy
ago indefinitely, ringing for nobody, with nothing on screen to say so.

The endpoint a browser hands over is a URL this server will afterwards fetch,
which is worth being careful with. The subscribe route takes only https, only
for a phone id of the right shape, and only from this site's own origin. The
client that posts to it refuses loopback, private and link local addresses, and
it decides that on the address the name actually resolved to rather than on the
name, which is the only check a second lookup cannot walk around. `-push-local`
lifts it for a push service on a bench, and `-push=false` turns the feature off
altogether.

The subscriptions themselves are memory, like the accounts, unless there is a
state file. A browser sends its own again on every visit, so without one a
restart costs at most the calls between it and the next time somebody opens the
page.

## The codec, and why the server has none

The telephone network usually speaks G.711, and WebCodecs does not.

The server does not learn a codec for this. It offers Opus, A-law and mu-law,
in whatever order `audio_codecs=` asked for, takes whichever the far end picks,
and forwards the payload untouched in both directions. When the far end chose
G.711 it says so, and the browser does the companding: a lookup table one way
and a dozen shifts the other, which costs the page almost nothing and the
server nothing at all. Opus is preferred where it is on offer, because then
nothing anywhere touches the audio, but most providers do not have it.

The resampling either side of G.711 is the part that needed care. Dropping five
samples in six without filtering first folds everything above 4 kHz back down
on top of the speech, and a filter short enough to be cheap is already several
decibels down at 3 kHz, which is where the difference between "s" and "f"
lives. The one in `web/telephony.js` was measured rather than guessed: flat to
3 kHz, a decibel down at 3.4, and 63 dB down by 6. `telephony_test.js` checks
that, so a later tidy-up cannot quietly undo it.

## Transports, and getting through NAT

SIP over UDP is what a hardphone does on a LAN. Providers increasingly want TCP
and some answer on nothing else, so the account line picks. Media is always
plain RTP over UDP.

RTP goes to wherever the far end's packets came from rather than to the address
in its session description, which is what carries audio through NAT. The
signalling learns the address the registrar actually sees from the `received`
and `rport` it writes into the Via, and puts that in Contact and in the SDP.
Between them these cover the ordinary case of a server behind a home router. A
server behind a firewall you control needs the `-sip-rtp` range opened.

## What it is not

There is no TLS and no SRTP, so a provider that insists on encrypted signalling
or encrypted media will not work. There is no transfer, no hold, no conference
and no voicemail.

Any browser that can open this page can ask the server to register somewhere.
That is the point of the feature, and it is also a thing worth knowing before
putting it on the public internet.

## Requirements

WebCodecs, which means Chrome, Edge, or Firefox 130 and later. Go 1.22 for the
routing patterns.

Notifications need a service worker and a push subscription, which those same
browsers have. On iOS it is Safari 16.4 and later, and only for a page that has
been added to the home screen and opened from there; the opening screen says so
when it finds itself in a browser that will not carry them.

## Tests

    go test ./...
    node telephony_test.js
    node playback_test.js
    node dialer_test.js
    node worker_test.js

The tests drive the server with their own WebSocket client rather than the one
in `internal/ws`, so both ends of the framing get checked against each other.
The SIP tests do the same: `internal/phone` runs against a small telephone
system written from the RFC inside the test, rather than against `internal/sip`,
because a stack tested against itself agrees with itself and proves nothing.
That is not a hypothetical; it is what caught the phone matching the ACK to a
2xx by its branch, which is the one ACK that carries a new one.

It also counts the bindings it was asked to hold, which is how the tests show
that two browsers on one account are one registration rather than two racing
ones.

That switch can also be told to stonewall: to answer every REGISTER with a 401
carrying a nonce it has never used before, which is what a registrar does to a
phone whose password is wrong. Answering each of those as it arrives is an
endless loop at network speed, and a mistyped password becomes a login attack
on somebody else's server. A phone gets three attempts and then waits a minute.

`node telephony_test.js` checks the browser's G.711 and the filters around it,
which is most of the real signal processing anywhere in this program.

`node playback_test.js` runs the jitter buffer, which is the rest of it, in a
few lines of stub that stand in for an AudioWorkletGlobalScope. What it
measures is steps: a tone goes in, and nothing the buffer does to it may move
the output further between two samples than the tone moves by itself. That one
number covers all three of the places audio gets cut, because a shed frame, a
buffer that ran dry and a packet that never arrived all leave the same edge
behind. It also checks the opposite, that a stream with nothing wrong with it
comes back out sample for sample, since ramps applied to an ordinary frame
boundary would smooth a call into mush and every seam check would still pass.
So would ramps that simply faded the audio away, which is why the level is
measured alongside.

`internal/state` is tested against what actually goes wrong with a file: half a
write, a file written by a different build, a key that has changed, and a file
somebody edited. Saving into a directory it cannot write to has to leave the
old file exactly as it was and nothing lying around beside it, because half a
state file is every telephone silent rather than the last few minutes lost. The
test that earns its keep most is the one that reads the file back as bytes and
fails if the password, the address or the account name appears anywhere in it.

`node dialer_test.js` runs the page itself against a stub browser, driving it
through an account typed in and registered, one refused, one that does not
parse at all, a call placed, a call received, a second line to call out on, the
keypad, the keyboard, and the notifications, down to what it does when the
server turns out to have a different signing key than the one this browser
subscribed with. All of them need only node, no framework and no browser.

Two of its cases are there because the bug was real. One gives the page a
suspended AudioContext whose `resume()` never settles, which is what a browser
actually hands an untouched page: anything awaiting that is waiting for a
click, and for a while the socket was. The other is the log, which must not be
on the page without `?debug=1` and must have everything in it with the flag.

`node worker_test.js` drives the service worker with no page in the picture at
all, which is the only way to see what it does: the page does not know a push
arrived and the server does not know what was made of one. It checks what gets
a notification and what it says, that tapping one reaches the telephone whether
or not a window is already open, and that a subscription the browser replaced
on its own is arranged again.

There is also a test that registers with a real provider, skipped unless you
point it at one:

    SIP_LIVE=1 SIP_ACCOUNT='"Desk" <sip:1001:secret@pbx.example.com;transport=tcp>' \
    go test . -run TestLiveThroughTheWholeStack -v

It goes the whole way the browser does, socket and all. It registers and
unregisters; it does not place a call.
