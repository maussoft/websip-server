# websocket-audio-server

A two party audio call over a WebSocket. Opening `/new` mints a random call
URL; you share that URL with the one other party, they open it in a browser,
and the two of you are the call. The browsers encode Opus with WebCodecs and
the Go server relays the packets between them.

The server is pure Go: standard library only, no dependencies, no cgo. It never
decodes audio. It checks that each packet is well formed Opus and hands the
bytes to the other side untouched.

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

    a2enmod proxy proxy_http proxy_wstunnel rewrite ssl
    a2ensite ws.belfabriek.app
    apache2ctl configtest && systemctl reload apache2

    certbot --apache -d ws.belfabriek.app

Redeploying later is `scp` the new binary and `systemctl restart
websocket-audio-server`. Calls in progress drop; there is nothing else to
migrate, because a room exists only while its two browsers are connected.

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
    curl -s https://ws.belfabriek.app/api/stats             # expect {"rooms":[]}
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
    web/                 the page, which is only a boot log
    web/worklets/        capture framing and the jitter buffer

## The wire

Control messages are JSON text frames. Audio is binary frames:

    byte  0     message type, always 0x01
    bytes 1-4   sequence number, big endian uint32
    bytes 5..   the Opus packet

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

A dialer. The call URL is the line; opening it puts you on that line without
transmitting anything. The green key picks up, which is when the microphone and
the audio graph are built, and it turns into a red key that hangs up. Beside it
are mute and an output picker. Level meters show both directions and a timer
runs while the call is up.

The console pane inside the dialer keeps the boot log: feature probes, the
codec configuration, the audio graph, every peer event, and a traffic line
every five seconds. It scrolls, and it stops following the tail once you scroll
back, so you can read what happened while the call continues.

Building the audio graph inside the click that picks up is also what keeps the
autoplay policy out of the way. A page that already holds a microphone stream
may start audio without asking for a further gesture.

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
allowed to ring.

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

### About the output button

`setSinkId` chooses an output *device*, and the button uses whichever form the
browser has: `AudioContext.setSinkId` where it exists, otherwise the audio is
routed through a media element and `HTMLMediaElement.setSinkId` picks the
device. Where neither exists the button is disabled.

There is no web API for the earpiece and loudspeaker switch on a phone. That is
a native routing concept; a browser exposes the devices the system offers and
nothing more, and on mobile that list is usually empty.

## Requirements

WebCodecs, which means Chrome, Edge, or Firefox 130 and later. Go 1.22 for the
routing patterns.

## Tests

    go test ./...

The tests drive the server with their own WebSocket client rather than the one
in `internal/ws`, so both ends of the framing get checked against each other.
