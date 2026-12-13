# Audio on datagrams, signalling on a stream

This plan was written for the telephone that used to be at `/`, and the code it
points at is gone. The idea applies to `internal/core` as well, which has its
audio on the same kind of frames, but the plan has not been worked out for it.

A plan for moving the one socket onto WebTransport over HTTP/3, with the audio
travelling as unreliable datagrams and everything else as a reliable stream.

The brief is that no feature changes. This document is written to that: the
accounts, the registrations, the park, the notifications, the state file, the
dialer and the stats all stay exactly as they are. The only thing that changes
is what carries the bytes, and the two places where the current transport is
quietly covering for the code above it.

## What is on the wire today

One WebSocket per browser, `GET /ws?p=<phone id>`, carrying four things that
have nothing to do with each other: the accounts text, the account and call
state, the SIP trace, and the call audio. Text frames are JSON control
messages, binary frames are audio. The interface is already narrow
(`internal/phone/browser.go:17`), and there is exactly one implementation of
it.

Audio is framed by `internal/audio`: one type byte naming the codec, a big
endian uint32 sequence number, then the payload, identical in both directions.
Opus at 16 kbps in 20 ms frames is about 40 bytes of payload, so 45 bytes on
the wire, fifty times a second in each direction. G.711 at 20 ms is 165 bytes.
The parser accepts G.711 packets up to 120 ms, which is 965 bytes, and that is
the largest frame this program can produce.

Both ends already treat audio as lossy even though nothing loses it. The page
counts gaps in the sequence number, tells the jitter buffer that a frame does
not continue the last one, and the worklet ramps the seam down to zero and back
so the join is a dip rather than a click (`web/app.js:1496`,
`web/worklets/playback-processor.js`). The server drops audio rather than
queueing it when a browser is not keeping up (`internal/phone/browser.go:150`),
and the page drops rather than queueing when the socket is backed up
(`web/app.js:1435`). Neither of those paths runs today, because TCP does not
lose anything. They were written for a transport that does.

That is the useful finding: the application protocol is already datagram
shaped. It is being carried on a transport that gives it more than it asked
for, and charges for it in latency.

## What the change is

| today | after |
| --- | --- |
| `GET /ws?p=...`, WebSocket upgrade over TCP | `new WebTransport("https://host/wt?p=...")` over QUIC |
| text frame, JSON control message | one bidirectional stream, length delimited JSON |
| binary frame, audio | one datagram per audio frame |
| WebSocket ping every 10s | QUIC keepalive and idle timeout |
| close code 4001, taken elsewhere | WebTransport close code, same meaning |
| message boundaries from the framing | boundaries from the datagram, or from the length prefix on the stream |

The control stream needs framing that the WebSocket gave away for free. A QUIC
stream is bytes, not messages. `json.Marshal` never emits a raw newline, and
the accounts text arrives escaped, so newline delimited JSON is enough and
costs one byte per message. On the Go side `json.Decoder` reads a stream of
values without needing the delimiter at all.

## What reliability is hiding

Two things have to be fixed before any of this, and both are worth fixing on
their own account, because both are shippable today under the existing
transport where they are exact no-ops.

### The outbound RTP clock is driven by arrivals, not by the sequence number

`fromBrowser` (`internal/phone/call.go:753`) hands each packet to
`rtp.Session.Send`, which advances the RTP timestamp by the duration of the
packet that just arrived (`internal/rtp/rtp.go:244`). The browser's own
sequence number, which is parsed into `audio.Packet.Sequence`, is not read on
this path at all.

Under TCP that is exactly right, because every packet arrives and arrives in
order. Under datagrams it is wrong in a way that gets worse as the call goes
on. A lost packet does not produce a gap in the RTP stream: it produces a
stream that is 20 ms shorter than the audio it claims to be, with a sequence
number space that shows no loss, so the far end does no concealment and hears
the call slowly running ahead of itself. Reordering is worse: the payloads
arrive in the wrong order and are stamped in arrival order, so the far end has
nothing to sort by and plays them as they came.

The fix is to step the timestamp by the browser's sequence number rather than
by arrivals, and to drop a packet whose sequence is not newer than the last one
seen. The duration of a packet that never arrived is not known, so a gap
advances by the last observed frame duration, falling back to the configured
`FrameMs`. In practice both ends run one frame size for the length of a call.

### The page queues audio in arrival order

`onAudioMessage` (`web/app.js:1496`) sets `lastSeq = seq` for every packet and
pushes every frame into the jitter buffer as it comes. A reordered packet is
therefore fed to the WebCodecs decoder out of order, which is not valid input,
and queued behind audio that is newer than it. The existing gap arithmetic
ignores a backwards step because it only counts small forward ones, so nothing
notices.

The fix is one comparison: a packet older than the newest one seen is dropped
and counted. Concealment for it already exists, because that is what the seam
ramp is for.

Neither fix changes anything a user can see, and neither needs WebTransport.
They are the price of the current transport not being the only transport, and
they should go in first and separately.

## The server side

`phone.Conn` is already the seam, but it is WebSocket shaped: opcodes, a ping,
a uint16 close code. Two changes make it carry both transports without the
layer above knowing.

First, split the write path. `browser.writeLoop` drains one channel for both
audio and control (`internal/phone/browser.go:183`), which is correct when
there is one ordered pipe and wrong when there are two: a control message must
not be able to delay a datagram, which is the whole point of the exercise. The
`outMsg{op, data}` shape maps one to one onto the two destinations, so this is
a split of one channel into two and a select over both.

Second, widen the interface: `SendControl([]byte)` and `SendAudio([]byte)`
instead of an opcode, `Close(code, reason)` keeping its meaning, and `Ping()`
becoming a transport detail that the WebSocket implementation keeps and the
WebTransport one satisfies with the QUIC keepalive. `readLoop` becomes two
loops, one per source.

Then a new package, `internal/wt`, implementing that interface over
`webtransport.Session`: the accepted bidirectional stream for control, a
`SendDatagram` and `ReceiveDatagram` pair for audio. The handler gets an
`*http.Request` for the extended CONNECT, so the phone id still arrives as
`?p=`, and the Origin check that stops another site opening a telephone here is
the same function it is today (`internal/ws/ws.go:97`). WebTransport is not
subject to CORS, so that check is not optional.

`internal/audio`, `internal/sip`, `internal/rtp`, `internal/push` and
`internal/state` are untouched.

## The browser side

`connect()` (`web/app.js:1658`) grows a WebTransport attempt with the existing
WebSocket as the fallback, chosen once and remembered for the session. The
message handling underneath does not change: control messages still arrive as
JSON objects and go to `onControl`, audio still arrives as a `Uint8Array` and
goes to `onAudioMessage`.

The `bufferedAmount` ceiling at `web/app.js:1441` is a guess at how backed up a
socket is, and it can be deleted rather than ported. WebTransport has the real
thing: `datagrams.outgoingMaxAge` makes the browser drop audio that has been
waiting too long to be worth sending, which is exactly the rule that heuristic
was reaching for.

Two guards are needed. A frame larger than `datagrams.maxDatagramSize` cannot
be sent as a datagram; only a 120 ms G.711 frame comes close, and the answer is
to send an oversized frame on the control stream rather than to drop it. And
the close path must keep its behaviour exactly: close code 4001 stops the page
retrying and says the telephone was opened elsewhere (`web/app.js:1703`), and
the WebTransport close code has to mean the same thing.

## The dependency

This is the real decision, and it is not a technical one.

Go has no QUIC and no HTTP/3 in the standard library. `crypto/tls` has exposed
the QUIC handshake since 1.21, which is what makes third party QUIC stacks
possible, but everything above it is somebody else's code: packet protection,
loss recovery, congestion control, flow control, then HTTP/3 with QPACK, then
extended CONNECT, capsules and datagrams. Writing that is not a project, it is
a different project.

So the practical route is `github.com/quic-go/webtransport-go` on
`github.com/quic-go/quic-go`. As of July 2026 that is quic-go v0.62.0, and its
go.mod asks for Go 1.26. This repository declares `go 1.22` and builds with
go1.22.2, so the toolchain moves too. The modules that would enter the build
graph, leaving aside test only ones, are quic-go, webtransport-go, qpack,
httpsfv, and four `golang.org/x` modules: crypto, net, sync and sys.

The README states in three places that this program has no dependencies outside
the standard library, and the state package makes the point that an empty
dependency list is a stronger promise than merely having no cgo. That promise
does not survive this change. A build tag keeps the code out of the default
binary and keeps a stdlib only build honest, but go.mod and go.sum still carry
the modules unless the HTTP/3 listener lives in a module of its own. Either is
defensible. Pretending the promise is intact is not.

The other costs that follow from it: the binary grows from its current 9.9 MB
by whatever quic-go weighs, which is worth measuring rather than guessing;
`main_test.go:37` dials the socket by writing the handshake by hand over a TCP
connection, and the WebTransport equivalent needs a QUIC client, so the test
suite gains the dependency as well; and `dialer_test.js:206` fakes
`global.WebSocket` in about a dozen lines, which becomes a fake WebTransport
with a datagram duplex and a stream.

## Deployment

Apache is in front of this today, terminating TLS and proxying to loopback
(`deploy/ws.belfabriek.app.conf`). Apache does not speak HTTP/3 and cannot
proxy WebTransport, so the server has to terminate TLS itself on UDP for this
endpoint. That is the largest operational change in the plan:

- The service needs the Let's Encrypt certificate and key, which a
  `DynamicUser=yes` unit under `ProtectSystem=strict` cannot read today.
  `LoadCredential=` or a deploy hook.
- It needs to reload that certificate on renewal, which Apache does for it now.
  That is new lifecycle code with a real failure mode: a telephone that stops
  working ninety days after it was deployed.
- UDP 443 needs binding, so either `CAP_NET_BIND_SERVICE` or a high port with a
  redirect. `RestrictAddressFamilies=AF_INET AF_INET6` already permits UDP.
- Some networks block UDP 443 outright. That is the reason the WebSocket stays
  rather than being replaced, and why this adds a transport rather than
  swapping one.

For development, `-tls` generates a self-signed certificate
(`main.go:373`). WebTransport will accept one through
`serverCertificateHashes`, but only on terms: X.509v3, ECDSA P-256, SHA-256,
and a validity period under two weeks. The generator already produces P-256 and
already computes the SHA-256 of the DER for the fingerprint it logs, which is
the exact value the page has to pass. The only change is `NotAfter`, from a
year to thirteen days, plus an endpoint or an injected constant so the page can
read the hash.

## What it buys

Head of line blocking is the substantive one. A lost TCP segment stops every
audio frame behind it until the retransmission arrives, and the audio that
arrives is by then too old to play, so it is either discarded or it becomes
permanent buffer depth. Every one of those is a packet the jitter buffer has to
absorb or shed. On a good network this is invisible. On a congested mobile
uplink at 2 to 5 percent loss and 150 ms of round trip, it is the difference
between a call that works and one that stutters, and a telephone in somebody's
pocket on a mobile network is the case this program exists for. With datagrams
a lost frame is a 20 ms gap that the seam ramp already conceals.

A call surviving a change of network is worth less than it was when this was
written, because the reconnect now works. The server was always able to hold a
call across a socket it had not yet noticed was dead; what was missing was the
page picking the audio back up on the way in, and that is fixed. So the
comparison is no longer a call that ends against a call that lives. It is a
gap of a second or two, being the reconnect backoff plus opening the microphone
again, against no gap at all.

That is still worth having, and there is one case it does not cover: a page
that was reloaded rather than reconnected has no user gesture behind it, and
the microphone may refuse to open without one. QUIC migrating rather than
reconnecting sidesteps the whole question. Whether a given browser genuinely
migrates rather than quietly reconnecting is worth testing rather than
assuming.

Setup is cheaper. A WebSocket costs a TCP handshake, a TLS handshake and an
HTTP upgrade before the first byte of audio; QUIC costs one round trip, or zero
on resumption. That matters most in the case the notifications exist for: a
push wakes a handset, the page opens, and a call is ringing against a thirty
second budget.

And the SIP trace stops competing with the audio. Reattaching a page sends the
whole trace backlog in one message (`internal/phone/phone.go`, in `attach`),
which today goes down the same TCP stream as the call that woke it. On a
separate stream it cannot delay a single frame.

## What it does not change

Worth stating, because it is the brief. No change to the accounts text or its
parsing, to registration, park or the 180 day hold, to push notifications, to
the state file, to the SIP stack, to RTP, to the codecs, to
the frame layout in `internal/audio`, to the dialer, to `/api/version`,
`/api/stats` or the push routes. The stats fields keep their names, though
`lost` and `stalled` begin to report numbers that were structurally zero
before, which is the point rather than a regression.

## The plan, in order

Each step stands on its own and can be shipped without the next one. The first
three are done.

1. Done. Sequence driven RTP timestamps on the browser to server path, with
   late and duplicate frames dropped. `rtp.Session.Skip` moves the stream clock
   across audio that never arrived without numbering a hole the far end never
   saw, and `inbound.step` in `internal/phone/call.go` decides how far. A
   sequence number that makes no sense resynchronises rather than becoming
   twenty seconds of silence.
2. Done. The page drops a frame that arrives after its successor, and one that
   arrives twice. The hole either left was already counted as lost when the
   frame after it turned up, so nothing is counted twice and no new figure
   appears on the screen.
3. Done. The write path is two paths: `writeControl` and `writeAudio`, each on
   its own goroutine, with `phone.Conn` widened to `SendControl` and
   `SendAudio` and its own close codes instead of a WebSocket's opcodes and
   numbering. `internal/phone/websocket.go` is the whole of what knows the
   difference, and it is the shape the second implementation slots into.
4. `internal/wt` behind a build tag, with a flag that is off by default. A
   second listener, no change to the default binary or the default deployment.
5. The page tries WebTransport and falls back to WebSocket, with a
   `?transport=` override so either can be tested deliberately.
6. Short lived dev certificate and the hash the page needs, so `-tls` still
   gives a working telephone on a laptop.
7. Deployment: the unit, the certificate, the firewall, and the note in the
   README saying which transport a given deployment is actually using.

Before step 4 is worth committing to, measure. Two builds, the same handset,
`tc netem` at 0, 1 and 5 percent loss with 150 ms of delay: time to first
audio after a push wake, packets concealed per minute, buffer depth held, and
whether a call survives wifi to mobile. If the numbers at 1 percent are a wash,
the dependency is not worth what it costs.

## Recommendation

Do 1 through 3 now. They are correctness debt that the current transport is
paying off on the code's behalf, they are small, and they leave the program
strictly better whether or not the rest ever happens.

Treat 4 onwards as a separate decision with evidence attached. It is a real
dependency on a large piece of somebody else's networking code, a second
transport to maintain and test forever, and a deployment that stops being one
Apache vhost. The engineering is straightforward. What is being traded is the
thing the README keeps promising, and that trade should be made deliberately,
against measured numbers from a bad network, rather than because HTTP/3 is the
newer protocol.
