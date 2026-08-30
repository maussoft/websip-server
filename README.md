# websocket-audio-server

A two party audio call over a WebSocket. Opening `/new` mints a random call
URL; you share that URL with the one other party, they open it in a browser,
and the two of you are the call. The browsers encode Opus with WebCodecs and
the Go server relays the packets between them.

It is also a telephone. Behind the badge in the header is a SIP account; give
it one and the server registers with your provider and the calls that arrive
ring the page, the way a desk phone does. The keypad dials out over the same
line. Tick the notifications box and it rings with the page closed too: the
server holds the line and pushes the call at the handset, with no Firebase
project, no Apple developer account and no service to sign up for.

The server is pure Go: standard library only, no dependencies, no cgo. It never
decodes audio, not even for a telephone call. It checks that each packet is
well formed and hands the bytes to the other side untouched.

## Running it

    go run .

Then open http://localhost:8080/ and share the URL you land on.

Microphones and WebCodecs are only available in a secure context. `localhost`
counts; a hostname that happens to resolve to 127.0.0.1 does not, so testing on
a real hostname needs https:

    deploy/certs.sh webmail.103mail.com
    go run . -addr :8443 \
        -cert deploy/certs/webmail.103mail.com.crt \
        -key deploy/certs/webmail.103mail.com.key

Import `deploy/certs/local-ca.crt` once and the browser stops warning. There is
also `-tls`, which generates a throwaway certificate at startup for a quick
test you are willing to click through.

Useful flags: `-addr`, `-bitrate`, `-frame-ms`, `-max-rooms`, and `-dev` to
serve the web assets from disk instead of the copy embedded in the binary.

For the telephone line: `-sip=false` turns it off entirely, `-sip-rtp` sets the
UDP port range call audio runs on (`40000-40200` by default) and `-sip-host`
overrides the address advertised to the SIP server, for the cases where it
cannot be worked out. `-sip-park` is how long a line stays registered after its
page has closed (24h), and `-sip-ring` how long a call is held ringing while
the handset it was pushed at wakes up (30s).

For the notifications: `-push=false` turns them off, `-push-key` says where the
signing keypair lives (`$STATE_DIRECTORY/vapid.key` under systemd, `vapid.key`
otherwise), `-push-subject` sets the contact address put in the signed token,
and `-push-local` allows push endpoints on private addresses, which only a test
bench needs.

`GET /api/stats` reports the live calls and what each party is sending.

## Deploying behind Apache

The whole program is one static binary with the web assets embedded, so a
deploy is a file copy and a restart. Apache terminates TLS and the service
listens on the loopback.

Build for the server's architecture, from this directory:

    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" \
        -o websocket-audio-server .

Copy it and the two files in `deploy/` to the machine:

    scp websocket-audio-server root@ws.belfabriek.app:/usr/local/bin/
    scp deploy/websocket-audio-server.service root@ws.belfabriek.app:/etc/systemd/system/
    scp deploy/ws.belfabriek.app.conf root@ws.belfabriek.app:/etc/apache2/sites-available/

Then, on the machine:

    systemctl daemon-reload
    systemctl enable --now websocket-audio-server

    a2enmod headers proxy proxy_http proxy_wstunnel rewrite ssl
    a2ensite ws.belfabriek.app
    apache2ctl configtest && systemctl reload apache2

    certbot --apache -d ws.belfabriek.app

Redeploying later is `scp` the new binary and `systemctl restart
websocket-audio-server`. Calls in progress drop and so do the push
subscriptions, which every browser sends again the next time it opens its call
URL. The one thing that must survive is the signing key in the unit's
`StateDirectory`: replace it and every browser that had subscribed goes quiet
until it visits again.

Coming from a build without notifications, the unit has to go over as well,
once, because it is the `StateDirectory=` line in it that gives the service
somewhere to keep that key:

    scp deploy/websocket-audio-server.service root@ws.belfabriek.app:/etc/systemd/system/
    systemctl daemon-reload && systemctl restart websocket-audio-server

Without it the log says `notifications are off: no usable push key` and the
telephone runs on without them, which is the point: an extra that cannot be set
up does not take the calls down with it.

### The one setting that will catch you

`ProxyPreserveHost On`. The server refuses a websocket handshake whose `Origin`
does not match its `Host`, which is what stops another site from opening calls
on this one. Proxied without it the server sees `Host: 127.0.0.1:8080`, no
browser Origin can ever match that, and every call fails the handshake with
403 while the page itself loads perfectly. It looks like a bug in the audio
and it is a line in the vhost.

### Checking it works

    systemctl status websocket-audio-server
    curl -sI https://ws.belfabriek.app/new | head -1        # expect 303
    curl -s https://ws.belfabriek.app/api/version           # which build is answering
    curl -s https://ws.belfabriek.app/api/stats             # expect {"rooms":[]}
    curl -s https://ws.belfabriek.app/api/push/key          # expect a base64url key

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
    journalctl -u websocket-audio-server -f              # joins, leaves, packet counts

## How it fits together

    browser A                        server                     browser B
    mic -> AudioWorklet                                    AudioWorklet -> out
        -> AudioEncoder (opus)                        AudioDecoder (opus) <-
        -> WebSocket  ---->  validate framing, relay  ---->  WebSocket

The browser does the codec work through WebCodecs, so the server needs no Opus
library. It still parses the packet headers, because relaying bytes nobody
checked is how a server ends up forwarding whatever anyone sends.

    main.go              routing, call URLs, TLS
    internal/ws          the WebSocket protocol, RFC 6455, standard library only
    internal/hub         rooms of two, and the relay
    internal/opus        Opus packet framing, parsed but not decoded
    internal/sip         registering, ringing and dialling, RFC 3261
    internal/sdp         session descriptions, enough of RFC 4566 for one stream
    internal/rtp         the audio of a telephone call, and its keypad tones
    internal/phone       the glue: a telephone call as a party in a room
    internal/push        Web Push, so a call can ring a page nobody has open
    web/                 the page, which is only a boot log
    web/start.html       the front door: which call is this browser's own
    web/sw.js            the service worker, which is the ring with no page
    web/telephony.js     G.711 and the resampling either side of it
    web/worklets/        capture framing and the jitter buffer

A telephone call joins a room as an ordinary peer whose transport happens to be
RTP instead of a WebSocket. Everything above that point, the ringing, the
answering, the relaying, is the code that was already there. That is the whole
reason a connection is an interface in `internal/hub`.

## The wire

Control messages are JSON text frames. Audio is binary frames:

    byte  0     message type, which is also the codec of what follows
    bytes 1-4   sequence number, big endian uint32
    bytes 5..   the payload

    0x01  Opus, which is what two browsers speak to each other
    0x02  G.711 mu-law, 8 kHz
    0x03  G.711 A-law, 8 kHz

The codec is in the message rather than agreed in advance, so either side can
change what it sends without a handshake to get out of step with. It only ever
changes for a telephone call, where the network at the far end chooses.

A room holds at most two parties, so a packet needs no sender id. The sequence
number exists so each side can see what it lost.

The server sends `hello` on connect, then `peer-join`, `peer-leave` and
`peer-state` as the other side comes and goes. A third browser opening the same
URL gets an `error` with code `room_full` and is closed with status 4001.

The socket carries a session token, `/ws/<id>?s=<token>`, which identifies the
browser rather than the connection. A phone that moves from wifi to mobile data
reconnects long before the server has noticed the old connection is dead, and
without the token it would be counted as a third party and refused from its own
call. With it the returning browser takes its own slot back, keeping the role
it had, and the other party is never told that anybody left. The client also
treats `room_full` as something to wait out rather than a refusal, because a
slot held by a connection that is already gone frees itself.

## The page

A dialer, and all of it is on the page at once: the figures, the level meters
for both directions, the number, the keypad, the log, and the keys. The call
URL is the line; opening it puts you on that line without transmitting
anything. The green key picks up, which is when the microphone and the audio
graph are built, and it turns into a red key that hangs up. Beside it are mute
and an output picker. A timer runs while the call is up, and the status line
along the foot says where the call stands.

The row in the middle is the room's name and the number to ring at once, with
the button that copies the URL of this phone on one side of it and a rubber on
the other. Left empty the field shows the room, which is who the green key
calls; type a number into it, or tap one out on the keypad below, and that is
what the green key rings instead. The badge in the header says who holds the
line, or where the telephone line stands once there is one, and either badge is
the way into the account behind it.

The console pane under the keypad keeps the boot log: feature probes, the codec
configuration, the audio graph, every peer event, and a traffic line every five
seconds. It scrolls, and it stops following the tail once you scroll back, so
you can read what happened while the call continues. It takes whatever room the
rest of the dialer leaves over, down to nothing on a screen that has none.

Building the audio graph inside the click that picks up is also what keeps the
autoplay policy out of the way. A page that already holds a microphone stream
may start audio without asking for a further gesture.

### The keypad

The keypad stands on the phone, under the number it is typing into, rather
than opening on top of anything. It dials out over the telephone line, and once
a call is up the same keys send the tones an IVR asks for. The green key is
what places the call, so the pad has no call button of its own. On a desktop
the number keys work straight from the keyboard, backspace deletes, and enter
dials.

Both of those need a line, so without one every key that puts a digit anywhere
is dead and the field at the top is only the room's name. A registration the
provider refuses says so on the page, in the words the registrar used, rather
than in a tooltip: a wrong password is the commonest thing to get wrong here.

### Who calls whom

Either party may place the call. Whoever presses the green key first is the
caller and hears ringback; the other one's phone rings and its green key
answers. There is no waiting for permission, so a line is never left with two
browsers each expecting the other to start.

Holding the line is a separate thing, and it is the browser that opened the URL
first. The server decides that, because only the server knows who arrived
first, and it says so in `hello`; if that party leaves, the one still there is
promoted and told with a `role` message. It is what the badge beside the line
number reports, and it settles nothing about who calls.

### Ringing

The other browser rings once you have picked up and it has not, which is what
makes you the caller and it the called party. Meanwhile you hear ringback for
as long as you are waiting for the other side, whether it is on the line yet
or not. Both are 425 Hz, the European tone, synthesised with an oscillator
whose cadence is shaped on the audio clock, so there are no sound files to
ship. When the other party hangs up on a call that was actually connected you
get the busy tone, half a second on and half a second off, and once it has
beeped itself out the call ends rather than going back to ringing a line
nobody is on. The called party's ring is the hard part. A browser will not let
a page nobody has touched make a sound, and no API asks for an exemption.
There is one door: a site holding the microphone permission is trusted to play
audio, and a phone page holds it as soon as it has placed one call. So the
page tries to arm the ringer at load and reports which case it is in: armed,
or waiting for the microphone grant, the site's autoplay permission, or a
click. A flashing tab title runs alongside it, because it needs no permission
at all and a tab that is not on screen may not be heard even when the page is
allowed to ring. None of this reaches a page that is not open at all, which is
what the notifications below are for.

### About latency

The dialer reports mouth to ear, the jitter buffer depth, and the round trip.
The round trip is measured by bouncing a timestamp off the other party and back,
so it is read on one clock and needs no agreement between the two machines.

Latency in a design like this tends to creep upward, and the jitter buffer is
where it collects. Two clocks are never identical: if the far microphone runs a
few parts per million fast the buffer grows, and every stall that empties it
adds another prebuffer's worth on the way back up. A buffer that can only grow
turns a call into a ratchet. This one sheds a frame when it is holding more
than it needs, picking the quietest frame queued so the seam lands in a pause.
The server queue is shallow for the same reason, and the browser drops rather
than letting a backed up socket bank audio it will deliver late.

Every one of those drops ends the same way: two pieces of audio that were never
next to each other get played back to back, and the step between them is what a
click is. The missing audio cannot be put back, but the seam can be left at zero
and come back from zero, so the buffer ramps a couple of milliseconds either
side of a shed, of a gap in the sequence numbers, and of the silence it falls
into when it runs dry. Two milliseconds is a couple of cycles of the lowest
pitch a voice reaches: short enough that none of the speech is audibly missing,
long enough that the edge is.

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

There is no web API for the earpiece and loudspeaker switch on a phone. That is
a native routing concept; a browser exposes the devices the system offers and
nothing more, and on mobile that list is usually empty.

## The telephone line

Behind the badge in the header is a SIP account: the server, the credentials,
and whether to register. They are kept in this browser's local storage and sent to the server
over the same socket the call runs on, because the server is the thing that has
to log in. It holds them in memory, never writes them anywhere and never logs
them. It gives the account up when the page closes, unless somebody has asked
to be notified about that room, in which case the registration is held so the
call can still be pushed at them.

A call that arrives becomes the second party in the room, so the page rings, the
green key answers and the red key hangs up, all of it the code that was already
there for a call from another browser. The keypad dials out over the same line,
and once a call is up it sends the tones an IVR asks for.

The line belongs to the browser that set it up. The other party in a room is a
guest on the call and cannot reconfigure the account or dial with it.

### Handing out a line in a QR code

Typing eleven fields into a phone held at arm's length is nobody's idea of a
setup, so an account can arrive in the URL instead. The whole config goes in one
query parameter, `sip`, as base64url encoded JSON:

    https://ws.belfabriek.app/c/abcd-efgh-jkmn?sip=eyJzZXJ2ZXIiOiJwYnguZXhhbXBsZS5jb20i...

One parameter rather than eleven because a QR code grows with every character it
carries, and base64url rather than hex or plain JSON because base64url needs no
escaping in a URL and is a third shorter than hex. The JSON is the same object
the page keeps in local storage:

    {
      "server": "pbx.example.com",
      "port": 5060,
      "transport": "udp",
      "domain": "example.com",
      "user": "1001",
      "authUser": "",
      "password": "secret",
      "displayName": "Front desk",
      "register": true,
      "expires": 300
    }

Only `server`, `user` and `password` are usually needed. `port` defaults to
5060, `transport` to `udp` (the only other value is `tcp`), `domain` to the
server, `authUser` to the user, `register` to true and `expires` to 300
seconds. There is an `enabled` field too, but leaving it out is the normal
thing: a config that names a server means to be used, so the line comes up
unless `"enabled": false` says otherwise. Anything else in the object is
ignored, and a field of the wrong type is coerced or replaced by its default,
because the server is handed this straight afterwards.

The page reads the parameter before it opens its socket, stores the account the
way a typed one is stored, and takes the parameter back out of the address bar
with `history.replaceState` so the password is not left standing in the URL,
the history, or whatever the copy button copies next. Any other query parameter
is left alone. A config that is not readable says so in the log and leaves the
phone as it was.

Building one, with `jq` and `qrencode`:

    sip=$(jq -jcn '{server:"pbx.example.com",user:"1001",password:"secret"}' \
        | basenc --base64url -w0 | tr -d '=')
    qrencode -o line.png "https://ws.belfabriek.app/new?sip=$sip"

`/new` and `/` mint a fresh room and carry the query along to it, so one code
hands out a line and a room to use it in rather than a room everybody who scans
it then shares. Naming a room with `/c/abcd-efgh-jkmn?sip=...` works too, for a
code that is meant to be one particular phone.

It is a working account with its password in it, so the code is worth the same
care as the password: anyone who photographs it has the line.

### Being rung with the page closed

A telephone that only rings while its page is open is not much of a telephone,
so notifications are not a setting: the page arranges them on every visit and
there is nothing to find and nothing to tick. They need no account anywhere. The browser subscribes with its own vendor's push service and
hands back an endpoint and two keys; the server posts to that endpoint a
message encrypted to those keys and signed with a keypair it generated for
itself. Chrome's endpoint is at Google, Firefox's at Mozilla and Safari's at
Apple, and none of the three is signed up with, configured, or able to read a
word of what it carries. Since iOS 16.4 that includes iPhones, for a page that
has been added to the home screen.

It is four short RFCs and no dependency: 8030 for the protocol, 8188 for the
content encoding, 8291 for the key agreement that feeds it, and 8292 for the
signature that says who sent it. `crypto/ecdh`, `crypto/ecdsa`, `crypto/aes`
and thirty lines of HKDF over `crypto/hmac` cover all of it. The examples in
8188 and 8291 are in the tests, byte for byte.

The keypair is the server's whole identity to those push services. It is
generated on first run and written to `vapid.key`, mode 0600, because every
subscription a browser has made is bound to the public half. Generate a new one
and every handset that had subscribed goes quiet. The page notices, at least:
it compares the key it subscribed with against the one the server is offering
and subscribes again when they differ, so a lost key costs a visit rather than
being permanent.

A notification is an invitation to a call, and it has to lead to one. The room
is two seats, and while a telephone call is in one of them the other is the
only way to answer it, so a handset arriving to find another browser already
sitting there used to be turned away with "this call already has two parties":
the notification led to a call that could not be taken. It now takes the seat,
provided the browser holding it has not answered. Two phones on one line work
exactly that way, both ringing and whichever is picked up getting the call, and
the one that lost it is told why rather than watching its line go dead. A call
that has been answered is a call in progress, and the room is then as full as
it looks.

The caller id is kept for that reason too. It goes out once, when the call
starts ringing, and a handset that arrives in the middle of the ringing was not
there to hear it; a telephone ringing with no idea who is calling is half a
telephone.

A call between two browsers is notified the same way. It needs it more, if
anything: a telephone call at least arrives at a registration the server is
holding, while a browser calling an empty room has nobody to relay to at all,
because with the other page shut there is no second seat in the room and
nothing whatever to ring. The page says when it is placing a call rather than
leaving the server to work it out, because picking a handset up looks identical
from the server whether it is a call being placed, a call being answered, or a
number being dialled down the telephone line, and only one of those three is
worth waking anybody for. The caller's own subscription is left out of the
ring, since a phone that buzzes about the call you are making is worse than one
that says nothing, and a party may only set a room off once every fifteen
seconds, because anybody holding the call URL can ask.

Behind that sits the other half of it, which is that the line now outlives the
page. When the last browser leaves a room the registration is kept standing for
`-sip-park`, so the call still arrives. The notification goes out with the
caller id on it, the caller hears ringback for `-sip-ring` while a telephone in
somebody's pocket lights up, and tapping the notification opens the call URL,
at which point the page takes its line back and finds the call still ringing.
If nobody comes the caller is told so with a 480 rather than left listening to
a phone that is never going to be picked up.

A line nobody has subscribed to is given up the moment the room empties, as it
always was. Holding a registration open in order to ring an empty room is worse
than useless, because the caller waits on it.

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
was taken away tells the server to stop holding a line on this browser's
behalf, because a subscription that can never show anything is a telephone left
off the hook.

In the settings is a test, and it is the first thing to reach for when a
telephone is silent. It goes all the way out to the push service, waits for the
answer, and puts that answer on the screen: a refused signature, a subscription
the browser has dropped, or nothing subscribed at all read very differently
from each other, and none of them can be told apart by waiting for somebody to
call. It shows its notification even with the settings screen in front of you,
because whether one appears at all is the question being asked. The server logs
the same thing, so `journalctl -u websocket-audio-server` says it too.

Nothing here can stop a phone killing the app, and nothing needs to: that is
what the push service is for, and the notification arrives whether the app is
running, suspended or gone. What does need saying is the case where it will
not, so a line that expects calls with no notifications behind it puts a
warning on the page itself rather than letting the first missed call be the
news.

The worker is served with `Cache-Control: no-cache` and the page asks for an
update on every visit. A browser goes on running the worker it already has
until it fetches a different one, and it only looks when it is not told to use
the cache; an app resumed from the switcher rather than opened may never
navigate at all. Without both of those a handset can run a worker from a deploy
ago indefinitely, ringing for nobody, with nothing on screen to say so.

### Which call is yours

The app starts at `/`. For a page, sending that to a freshly minted call URL is
the right default; for an installed telephone it is the wrong one, because the
number would change every time it was picked up and the notifications arranged
on the last one would be for a room nobody is in.

Which call is this browser's own is kept where the telephone account is kept,
in local storage, because it is the same kind of thing: something about this
browser rather than about this call. A server cannot read that, which is why
the root is a page rather than a redirect. It is a page with nothing to fetch
and nothing in it but the line that reads the key and goes, so the call is one
navigation away.

The one thing the browser cannot work out for itself is which calls are its
own, because a URL it was just given and a URL somebody sent look exactly
alike. So `/new` marks what it hands out, the page reads the mark before
anything can rewrite the address bar, writes the call down, and takes the mark
back out. A `/c/...` URL arriving without one is somebody else's: opening it
borrows their call for as long as the page is open and leaves your number where
it was. Being lent a telephone for an afternoon does not change your own.

Because of all that there is a `new` button beside the badges in the header. An
installed app has no address bar to type `/new` into, and a telephone that can
only ever be one number is not much better than one that is a different number
every time. It is disabled during a call, since walking out of one should take
more than a single tap.

The endpoint a browser hands over is a URL this server will afterwards fetch,
which is worth being careful with. The subscribe route takes only https, only
for a room id of the right shape, and only from this site's own origin. The
client that posts to it refuses loopback, private and link local addresses, and
it decides that on the address the name actually resolved to rather than on the
name, which is the only check a second lookup cannot walk around. `-push-local`
lifts it for a push service on a bench, and `-push=false` turns the feature off
altogether.

The subscriptions themselves are memory, like the rooms and like the accounts.
A browser sends its own again on every visit, so a restart costs at most the
calls between it and the next time somebody opens the page.

### The codec, and why the server still has none

Two browsers speak Opus and the server passes the packets along without looking
inside them. A telephone network usually speaks G.711, and WebCodecs does not.

The server does not learn a codec for this. It offers Opus, A-law and mu-law,
takes whichever the far end picks, and forwards the payload untouched in both
directions. When the far end chose G.711 it says so, and the browser does the
companding: a lookup table one way and a dozen shifts the other, which costs the
page almost nothing and the server nothing at all. Opus is preferred where it is
on offer, because then nothing anywhere touches the audio, but most providers do
not have it.

The resampling either side of G.711 is the part that needed care. Dropping five
samples in six without filtering first folds everything above 4 kHz back down on
top of the speech, and a filter short enough to be cheap is already several
decibels down at 3 kHz, which is where the difference between "s" and "f" lives.
The one in `web/telephony.js` was measured rather than guessed: flat to 3 kHz, a
decibel down at 3.4, and 63 dB down by 6. `telephony_test.js` checks that, so a
later tidy-up cannot quietly undo it.

### Transports, and getting through NAT

SIP over UDP is what a hardphone does on a LAN. Providers increasingly want TCP
and some answer on nothing else, so the settings screen picks. Media is always
plain RTP over UDP.

RTP goes to wherever the far end's packets came from rather than to the address
in its session description, which is what carries audio through NAT. The
signalling learns the address the registrar actually sees from the `received`
and `rport` it writes into the Via, and puts that in Contact and in the SDP.
Between them these cover the ordinary case of a server behind a home router. A
server behind a firewall you control needs the `-sip-rtp` range opened.

### What it is not

There is no TLS and no SRTP, so a provider that insists on encrypted signalling
or encrypted media will not work. There is no transfer, no hold, no conference
and no voicemail. It is one account, one line, one call at a time, which is what
a desk phone is.

Any browser that can open a call URL can ask the server to register somewhere.
That is the point of the feature, and it is also a thing worth knowing before
putting it on the public internet: `-sip=false` turns it off.

## Requirements

WebCodecs, which means Chrome, Edge, or Firefox 130 and later. Go 1.22 for the
routing patterns.

Notifications need a service worker and a push subscription, which those same
browsers have. On iOS it is Safari 16.4 and later, and only for a page that has
been added to the home screen and opened from there; the settings box says so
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

`node dialer_test.js` runs the page itself against a stub browser, driving it
through a call placed, a call received, a call refused, the keyboard, a line
that arrives in the URL, and the notification toggle, down to what it does when
the server turns out to have a different signing key than the one this browser
subscribed with. All three need only node, no framework and no browser.

`node worker_test.js` drives the service worker with no page in the picture at
all, which is the only way to see what it does: the page does not know a push
arrived and the server does not know what was made of one. It checks what gets
a notification and what does not, that tapping one reaches the call whether or
not a window is already open, and that a subscription the browser replaced on
its own is arranged again. Both of the ways this has been wrong so far were in
there, and both are now cases in that file.

That last one earns its keep. The failure that prompted it was a call arriving
after an outgoing one and finding a phone that would not ring, and underneath
it were three separate faults.

The one that actually did it: a call ends by saying so and then closing, and
the leg read those with a single select over both. Go picks at random when both
are ready, so the goodbye was dropped about half the time. The page was left
with only a departure, which for a call that had never connected it correctly
reads as nobody having arrived yet, so it stayed off hook waiting and a later
call had nothing to ring.

The other two were found while looking for the first. A switch that refuses a
number answers before the dial that asked has returned, which left the line
holding a call that was already over; that one needs the response to arrive
inside a few microseconds, so it takes a loopback switch to see it. And a
response whose reason phrase is empty, which RFC 3261 permits, was rejected by
the parser and never seen at all.

There is also a test that registers with a real provider, skipped unless you
point it at one:

    SIP_LIVE=1 SIP_SERVER=pbx.example.com SIP_TRANSPORT=tcp \
    SIP_DOMAIN=example.com SIP_USER=1001 SIP_PASS=secret \
    go test . -run TestLiveThroughTheWholeStack -v

It goes the whole way the browser does, socket and all. It registers and
unregisters; it does not place a call.
