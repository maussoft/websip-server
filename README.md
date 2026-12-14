# websip-server

Calls, chat and files between people who have an account here. You confirm an
email address and choose a username, which is all that others need to call you or
write to you. Up to eight people can chat and call in a group. You can be logged in on several devices at once. Whoever brings a SIP account of their own can call ordinary
phone numbers with it as well.

The website, with recordings of how it works, is at
<https://www.maussoft.com/websip/>.

The page at `/` is the client, and this server is everything behind it. What the
two say to each other is in [PROTOCOL.md](PROTOCOL.md).

The server is pure Go: standard library only, no dependencies, no cgo. It never
decodes audio and never converts one codec into another.

## Running it

    go run . -dev

Then open http://localhost:8080/ in two browsers. With `-dev` the page is served
from `web/` on disk, and the codes that would be mailed are in the log.

Microphones and WebCodecs are only available in a secure context. `localhost`
counts; a hostname that happens to resolve to 127.0.0.1 does not, so testing on
a real hostname needs https:

    go run . -dev -addr :8443 -tls -tls-hosts webmail.103mail.com

`-tls` generates a throwaway certificate at startup and prints its SHA-256, for
a test you are willing to click the warning through. With a certificate of your
own, point `-cert` and `-key` at it instead and there is no warning to click.

### Settings

Every option below can be on the command line or in a file that `-config` names,
under the same name and without the dash:

    # /etc/websip-server.conf
    addr = 127.0.0.1:8080
    mail-from = websip <no-reply@example.com>
    push = true

A line that begins with `#` is a comment. What is on the command line goes
before what is in the file, and a name that does not exist stops the server from
starting. `deploy/websip-server.conf` has all of them with their defaults.

`resend-key` is a secret. It can only be in the file, because everybody on the
machine can see a command line, and the server does not start if everybody can
read the file it is in.

### Mail

An account takes an email address that was confirmed with a code. The codes are
mailed through [Resend](https://resend.com): verify your domain there, make an
API key that may only send, and put it in the settings as `resend-key`.
`-mail-from` is the address the mail is from, on that domain. Without the key
nobody can get an account or log in on a new device.

Resend sees the email addresses and the codes, and keeps a log of what it sent.

### Servers

Every account has a number behind its username: three digits for the server and
six random ones. Nobody is shown it. `-server-id` (100) is those three digits.
Give each server its own, choose it before there are accounts and do not change
it.

`-server-list` is for servers that will work together one day:

    server-list = 100=websip.example.com, 101=chat.example.org

It is checked at the start and not used, because there is no federation yet.
[FEDERATION.md](FEDERATION.md) says what has to be solved first.

### Limits

`-max-accounts` (1000) is how many accounts there can be, and `-mint-rate` (10)
how many one network address may make in a minute. An IPv6 /64 counts as one
address. Behind a proxy on the same machine the address comes from the last
entry in `X-Forwarded-For`, which Apache adds by itself; from anywhere else that
header is ignored.

`-max-file` is the largest file that is passed on, in MB, 1024 unless said
otherwise and 0 for no files at all. `-file-rate` (1000) is how fast each file is
passed on at most, in kbit/s, so that files leave room for calls. 0 is no limit.
`-max-group-file` (100) is the largest file for a group, in MB. Each person gets
it apart, so for seven people the sender uploads it seven times. `-max-subscribed` (10000) is how many
devices' notification subscriptions are remembered. It is there because a
subscription costs an unauthenticated POST, which nothing else limits.

### Calls

`-bitrate` (16000) and `-frame-ms` (20) are what clients are told to encode
with. `-ring` (30s) is how long a call rings, which has to leave a device that
was notified the time to wake up.

For the outside lines: `-outside=false` turns them off. `-sip-rtp` sets the UDP
port range their audio runs on (`40000-40200`), and `-sip-host` overrides the
address advertised to the provider, for the cases where it cannot be worked out.
`-outside-local` lets a line connect to a private address, such as a PBX on your
own network. Anybody with an account can then make the server connect to machines
there.

### Notifications

`-push=false` turns them off, `-push-key` says where the signing keypair lives
(`$STATE_DIRECTORY/vapid.key` under systemd, `vapid.key` otherwise),
`-push-subject` sets the contact address put in the signed token, and
`-push-local` allows push endpoints on private addresses, which only a test bench
needs.

## What is kept, and what is not

Chats are in memory only, in the page. Closing one, or the page, removes it, and
all that is left on the device is the account and the contacts. A message for
somebody who is not there waits on the device of the sender; the server only
remembers that there is one.

Files go from one browser to the other through the server, which stores nothing
and is not given the key. It does hand out the public keys, so that is no
protection against somebody who changes the server. Both have to be online.
Calls and messages are not encrypted end to end.

The server keeps the accounts: number, username, email address, blocked people,
outside line, and the devices with how to notify them. They are in `state.json`, in the
unit's `StateDirectory` under systemd and in the working directory otherwise. It
is replaced atomically, mode 0600, and an account is written there before it is
handed out. The accounts exist nowhere else, so back that file up.

### What protects it

The SIP passwords of the outside lines are in it. There is no way around that
part: sending a REGISTER means answering a digest challenge, answering one means
having the password, and a server that has to register after a restart with
nobody there to tell it anything has to have kept one. The key of an account is
only there as a hash.

The file is not encrypted. The server has to be able to read it by itself, so the
key would be on the same machine, and whoever can read the one can read the
other. What protects it is that only the service and root may read it. A backup
leaves that behind, so encrypt the backup, with a key that is not on this
machine.

A file that cannot be read stops the server from starting and is left as it is.
Put back a copy that can be, or move the file away to start with no accounts.

## Installing on Debian or Ubuntu

Every [release](https://github.com/maussoft/websip-server/releases) has a Debian
package for amd64, arm64 and armhf. Download the one for your machine and
install it:

    sudo apt install ./websip-server_1.0.0_amd64.deb

It runs the server as a service on 127.0.0.1:8080, with its settings in
`/etc/websip-server.conf`. What is left to do is in
`/usr/share/doc/websip-server/README.Debian`: the key to send mail with, and a
web server in front that does https. There is an example for Apache next to it.

`packaging/debian/build.sh 1.0.0` builds the packages in `dist/`, and
`scripts/release.sh` publishes a new release with them.

## Deploying behind Apache by hand

The whole program is one static binary with the web assets embedded, so a
deploy is a file copy and a restart. Apache terminates TLS and the service
listens on the loopback.

Build for the server's architecture, from this directory:

    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" \
        -o websip-server .

The first time, copy it, the unit, the settings and the vhost in `deploy/` to the
machine, as a user that may write there:

    scp websip-server root@ws.belfabriek.app:/usr/local/bin/
    scp deploy/websip-server.service root@ws.belfabriek.app:/etc/systemd/system/
    scp deploy/websip-server.conf root@ws.belfabriek.app:/etc/
    ssh root@ws.belfabriek.app chmod 600 /etc/websip-server.conf
    scp deploy/ws.belfabriek.app.conf root@ws.belfabriek.app:/etc/apache2/sites-available/

Then, on the machine:

    systemctl daemon-reload
    systemctl enable --now websip-server

    a2enmod headers proxy proxy_http proxy_wstunnel rewrite ssl
    a2ensite ws.belfabriek.app
    apache2ctl configtest && systemctl reload apache2

    certbot --apache -d ws.belfabriek.app

Set `resend-key` and `mail-from` in `/etc/websip-server.conf`.

Redeploying later is one command:

    ./deploy.sh

It builds the binary, copies it to the home folder of your ssh user, and lets
`sudo` move it into `/usr/local/bin` and restart the service. That user needs
`sudo` without a password for both. The script is not in git, because it names
the machine, so a new checkout needs one of its own:

    #!/bin/bash
    set -euo pipefail
    host=server.example.com
    cd "$(dirname "$0")"
    CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" \
        -o websip-server .
    scp websip-server "$host:websip-server"
    ssh "$host" 'sudo mv ~/websip-server /usr/local/bin/websip-server && sudo systemctl restart websip-server'

It replaces the binary without keeping the old one. To go back, check out the
commit from before and run it again. Only the binary is copied: a change to the
unit, the settings or the vhost has to be copied by hand, as above.

Clients come back by themselves, and a call in progress between
two people here does not survive it. The outside lines register again out of the
state file in the unit's `StateDirectory`, which is also where the signing key
of the notifications lives: replace that key and every browser that had
subscribed goes quiet until it visits again.

Without a writable `StateDirectory` the server does not start, or, if there is a
key but the file cannot be written, it runs and gives nobody an account.

### The one setting that will catch you

`ProxyPreserveHost On`. The server refuses a websocket handshake whose `Origin`
does not match its `Host`, which is what stops another site from opening a
connection on this one. Proxied without it the server sees `Host: 127.0.0.1:8080`,
no browser Origin can ever match that, and every call fails the handshake with
403 while the page itself loads perfectly. It looks like a bug in the audio and
it is a line in the vhost.

The other one is the paths of the sockets. They are `/ws` and `/file`, with no
trailing slash, so a `ProxyPass /ws/` matches nothing and the page never gets
past "connecting".

### Checking it works

    systemctl status websip-server
    curl -sI https://ws.belfabriek.app/ | head -1        # expect 200
    curl -s https://ws.belfabriek.app/api/version        # which build is answering
    curl -s https://ws.belfabriek.app/api/stats          # counts only
    curl -s https://ws.belfabriek.app/api/push/key       # expect a base64url key
    ls -l /var/lib/private/websip-server/       # state.json and vapid.key, both 0600

`/api/version` is there because "the deploy did not take" is the first thing
anybody says when a change does not show up, and until there is something to
compare there is no telling a stale binary from a stale browser from a change
that never worked. It fingerprints the web assets this binary is serving, so
one curl says which build is answering. An installed app never needs reinstalling to pick a change up: it
is not a bundle, it fetches the page from the server every time it opens. Only
the service worker is kept, and the page asks for an update of that on every
visit.

There is nothing to register anywhere for that key. It is generated on the
machine, it never leaves it, and the push services learn the public half from
the signature on each message. The only thing it needs is somewhere to be
written.

    journalctl -u websip-server -f              # errors, and accounts as they are made

## How it fits together

    browser --+                    +-- browser
              +-- WebSocket: core -+
    browser --+                    +-- SIP client -- provider -- telephone network

    main.go              options, routing, TLS
    config.go            the options from a file
    core.go              the core on a WebSocket, its part of the state, the mail
    internal/core        accounts, presence, chat, files and calls, without SIP
    internal/outside     a SIP account as the outside line of an account
    internal/mail        sending the codes that confirm an email address
    internal/push        Web Push, so a call can reach a page nobody has open
    internal/state       the state file
    internal/limit       how often is too often
    internal/public      whether an address is on the public internet
    internal/ws          the WebSocket protocol, RFC 6455
    internal/baresip     the account line of an outside line, read
    internal/sip         registering, ringing and dialling, RFC 3261
    internal/sdp         session descriptions, enough of RFC 4566 for one stream
    internal/rtp         the audio of a telephone call, and its keypad tones
    internal/audio       the frame layout
    internal/opus        Opus packet framing, parsed but not decoded
    web/app.js           the screens
    web/model.js         what the page knows: account, contacts, chats, the call
    web/connection.js    the WebSocket, and coming back when it is lost
    web/audio.js         the microphone, the codecs and the delay
    web/files.js         sending and receiving files, and their encryption
    web/push.js, sw.js   notifications, and the worker that shows them
    web/telephony.js     G.711 and the resampling either side of it
    web/worklets/        capture framing and the jitter buffer

The page has no build step and no framework.

## Delay

The call bar shows how long ago what you hear was said, between people here. It
is measured with a question and an answer that travel the way the audio does,
with the jitter buffer and the output added to it; PROTOCOL.md has the details.
The way from the microphone is missing from it, because no browser tells, so the
real delay is a little longer.

Delay in a design like this tends to creep upward, and the jitter buffer is
where it collects. Two clocks are never identical: if the far end runs a few
parts per million fast the buffer grows, and every stall that empties it adds
another prebuffer's worth on the way back up. This one sheds a frame when it is
holding more than it needs, picking the quietest frame queued so the seam lands
in a pause, and ramps a couple of milliseconds either side of every seam. The
page and the server both drop audio rather than queueing it for a connection
that cannot keep up.

## Silence

Between people here nothing is sent while nobody speaks, which saves about half
of what a call takes. What counts as silence follows the noise in the room. The
last frames before a sound are sent along with it, so that words keep their
beginning, and it takes half a second of quiet to stop. The other side fills the
pause with a very soft noise of its own, well below the room of the speaker, as
complete silence sounds like a call that was lost. Outside lines are always
sent everything.

## Which speaker a handset uses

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
out of the loudspeaker and nothing in the page can change that. It costs four lines to be ready for that to change,
and there is no second approach to fall back on.

## The outside line

A SIP account at a provider can be attached to an account under Settings. Calls to
and from the telephone network then go over it. The server registers the account
and holds the registration while its owner is away, as long as there is a
notification subscription to bring them back with.

The form writes an account the way baresip does:

    "Front desk" <sip:1001@pbx.example.com;transport=tcp>;regint=300

The parameters that do something are `auth_user=`, `regint=` (0 is a line that
only calls out), `outbound=` for a proxy, `audio_codecs=` with opus, pcma and
pcmu in the order to offer them, and `transport=` with udp or tcp.
`transport=tls`, a `sips:` address and `mediaenc=` are refused, because there is
no TLS and no SRTP here and the line would otherwise come up looking fine and
then not work.

### The codec, and why the server has none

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

### Transports, and getting through NAT

SIP goes over UDP or TCP, as the account says. Media is always plain RTP over
UDP.

RTP goes to wherever the far end's packets came from rather than to the address
in its session description, which is what carries audio through NAT. The
signalling learns the address the registrar actually sees from the `received`
and `rport` it writes into the Via, and puts that in Contact and in the SDP.
Between them these cover the ordinary case of a server behind a home router. A
server behind a firewall you control needs the `-sip-rtp` range opened.

## Requirements

WebCodecs, which means Chrome, Edge, or Firefox 130 and later. Building it
takes Go 1.27; an older Go from 1.21 on downloads that by itself.

Notifications need a service worker and a push subscription, which those same
browsers have. On iOS it is Safari 16.4 and later, and only for a page that has
been added to the home screen and opened from there.

## Tests

    go test ./...
    node --test messenger_test.mjs telephony_test.js playback_test.js

The Go tests drive the server with their own WebSocket client rather than the one
in `internal/ws`, so both ends of the framing get checked against each other.
`internal/outside` does the same against a small provider written inside the
test.

`messenger_test.mjs` checks what the page knows and does with it, the encryption
of files, the measuring of the delay, and the leaving out of silence. `telephony_test.js` checks the
browser's G.711 and the filters around it. `playback_test.js` runs the jitter
buffer: a tone goes in, and nothing the buffer does to it may move the output
further between two samples than the tone moves by itself.
