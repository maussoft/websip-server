# The websip protocol

A proposal, not yet what the code does. It describes how a client talks to the
server once SIP is no longer used inside it. SIP stays at one edge, as the way
to reach the telephone network through somebody's own provider.

    browser --+                    +-- browser
              +-- WebSocket: core -+
    browser --+                    +-- SIP client -- provider -- telephone network

Two rules keep it simple:

- The core knows numbers and calls between two ends. It knows nothing
  about SIP, and everything between websip users works with no SIP in sight.
- The server passes things on. Message text and file contents are never
  stored, logged or traced.

## Numbers

An account is a six digit **number**, the **email address** it was made with,
and a **key**, 144 random bits that the server hands out once. The server keeps
only a SHA-256 hash of the key. That is enough for a key this long, and it means
the state file no longer holds anything one can log in with. (It can today,
because SIP needs the password itself.)

An email address has one number. It is there to get an account and to get it
back, and nobody but its owner is ever shown it.

An account is logged in on one **device** at a time, a device being one browser
or app with a random id it made itself. Logging in on another moves the account
there.

## The connection

One WebSocket at `/ws`. Text frames are JSON control messages, and binary
frames are call audio. Files use a connection of their own, so that they cannot
hold up a call.

Every message has a `type`. One the client wants an answer to has an `id` as
well, and is answered by exactly one of:

    {"type": "ok", "re": 7, ...}
    {"type": "error", "re": 7, "code": "busy", "text": "..."}

`code` is for the program and `text` is for a person. The codes are listed at
the end.

There is one version of the protocol. The server sends it on connecting, and a
client that has another one reloads itself. Older versions are not supported.

### Logging in

    server  {"type": "hello", "version": 1, "audio": {"frameMs": 20, "bitrate": 24000}}

    client  {"type": "login", "id": 1, "number": "482913", "key": "...", "device": "9f2c..."}
    server  {"type": "ok", "re": 1, "email": "mara@example.com", "name": "Front desk", "line": null, "call": null, "blocked": []}

A device without a key gets one by confirming an email address, described
below. Nothing but `login`, `email` and `confirm` is accepted before logging in.

The key is never in a URL, where it would end up in an access log. Failed logins
are limited per network address, and an unknown number gets the same answer as a
wrong key. They are not limited per number: the key is too long to guess, and
such a limit would let anybody lock somebody else out.

A device that logs in while it still has an older connection replaces it. That
is what a phone changing networks looks like. `call` is then the call it was
on, which carries on:

    {"call": "c81f", "state": "up", "number": "100456", "name": "Jan", "incoming": false}

An incoming call that is still ringing comes as `incoming`, after the answer.

### Confirming an email address

    client  {"type": "email", "id": 1, "email": "mara@example.com", "device": "9f2c..."}
    server  {"type": "ok", "re": 1}

    client  {"type": "confirm", "id": 2, "email": "mara@example.com", "code": "KTRWMB", "device": "9f2c..."}
    server  {"type": "ok", "re": 2, "new": true, "number": "482913", "key": "Vzg-9oHG...", ...}

`email` sends a code to the address. The answer is the same whether or not the
address has a number, so that nobody can find out who is here. `ok` means that
the mail was handed over, not that it arrived.

The code is six letters, A to Z, in either case. They are letters so that nobody
takes the code for their number. The mail has the code and no link, because a
link could open in another browser than the one that is waiting for it.

A code belongs to the address and the device that asked for it, so that a
stranger who asks for one cannot use up somebody else's attempts. It works once,
for 15 minutes and for five attempts, and asking again replaces it. A wrong one
is answered with how many attempts are left:

    server  {"type": "error", "re": 2, "code": "code", "left": 3, "text": "..."}

With `left` at 0 the code is gone, as it is when it has expired or never
existed. The server keeps codes in memory only. After a restart people ask for
a new one.

`confirm` logs in as well, and its answer has everything that of `login` has. If
the address has no number yet it gets one, and `new` is true. The account is on
disk before the key is sent.

Requests for a code are limited per email address and per network address, and
so are new accounts per network address. Email addresses are compared without
regard to case.

### Getting a number back

If the address has a number already, `confirm` gives that number with a new
key, and `new` is false. The old key stops working, since the server cannot
hand it out again and it may be in the wrong hands.

If the account is on another device, the client has to ask first:

    server  {"type": "error", "re": 2, "code": "elsewhere", "number": "482913", "text": "..."}
    client  {"type": "confirm", "id": 3, "email": "mara@example.com", "code": "KTRWMB", "device": "9f2c...", "move": true}

Only a right code gets this answer. It does not use up the code or an attempt,
and until the `move` nothing changes for the other device. What happens then is
described next, except that the old device, if it was not connected, gets `login`
instead of `elsewhere` when it comes back, because its key is no longer valid.

Name, blocked numbers and outside line come along. Contacts do not.

### Moving to another device

An account belongs to the device that logged in last, also while that one is
not connected. Another device with the right key gets the error `elsewhere`,
and the client asks whether to move the account. If so it logs in again with
`"move": true`. The server ends a running call, forgets the notification
subscription of the old device, and tells it if it is connected:

    server  {"type": "moved"}

If it is not, it gets `elsewhere` when it next logs in. Either way it does not
try again by itself, or the two would keep taking the account from each other. Open chats and contacts stay behind on the
old device, since the server has neither.

    {"type": "name", "id": 2, "name": "Front desk"}     what others see
    {"type": "delete", "id": 3, "key": "..."}           the account and all that goes with it
    {"type": "block", "id": 4, "number": "100789"}
    {"type": "unblock", "id": 5, "number": "100789"}

### Blocking

Anybody who knows a number can call it and write to it, as with a telephone,
until they are blocked. Somebody who is blocked is not told. To them the other
is offline: calls end with `no-answer` after the usual time, and messages go on
waiting. The blocked person causes no notifications.

The server keeps the list, because it has to act on it when the device is not
there. `login` returns it as `blocked`. It works on websip numbers, not on
callers from outside.

## Presence

A number is online when its device is connected. Being reachable by push
notification does not count. Whoever has not been mentioned is offline.

    client  {"type": "watch", "numbers": ["100123", "100456"]}
    server  {"type": "presence", "number": "100123", "online": true}

`watch` is the whole contact list, sent after logging in and when it changes.
The server holds it in memory while the device is connected, for at most 1000
numbers. Somebody who is blocked always sees the other as offline.

Presence is only shown to people who have each other in their lists. Anybody
else appears offline, with no way to tell the difference. Otherwise a script
could follow when every number on the server is awake.

## Calls

A number has one call at a time.

    caller  {"type": "call", "id": 4, "to": "100456"}
    server  {"type": "ok", "re": 4, "call": "c81f"}

    callee  {"type": "incoming", "call": "c81f", "from": "482913", "name": "Front desk"}
    callee  {"type": "answer", "id": 9, "call": "c81f"}

    caller  {"type": "call-state", "call": "c81f", "state": "ringing"}
    both    {"type": "call-state", "call": "c81f", "state": "up", "codec": "opus", "name": "Jan"}
    either  {"type": "hangup", "id": 5, "call": "c81f"}
    both    {"type": "call-state", "call": "c81f", "state": "ended", "reason": "hangup"}

`state` is `ringing`, `up` or `ended`. `reason` is `hangup`, `declined`, `busy`,
`no-answer`, `moved` (to another device) or `failed` (a connection was lost).

`{"type": "decline", "id": 6, "call": "c81f"}` declines. Every incoming call
also sends a notification, because a device that is connected may still be
asleep. It rings for 30 seconds and then ends with `no-answer`. A device that
logs in during that time gets `incoming` as usual.

The caller sees `ringing` whether or not anybody is there. Saying more would
tell strangers, and people who are blocked, who is online.

If a connection drops, the call waits 20 seconds for the device to come back.
When it does, the other side gets `up` once more.

### Audio

As it is today:

    byte  0     1 Opus, 2 G.711 mu-law, 3 G.711 A-law
    bytes 1-4   sequence number, big endian
    bytes 5..   the payload

Between websip users it is always Opus, wideband, and the server passes it from
one WebSocket to the other without looking inside. G.711 only occurs on outside
calls, and the browser converts it. Audio that a slow connection cannot take is
dropped and never queued, so that delay cannot build up.

Numbering may start again after an `up`, since a client that was reloaded does
not know where it was.

## Notifications

A subscription belongs to a device and is sent to `POST /api/push/subscribe`
with the device id, and not over the WebSocket. A browser may replace its
subscription while no page is open, and the service worker that hears of it has
no key to log in with. That makes the device id something to keep private, and
it is never shown to others.

## Chat

    sender    {"type": "message", "to": "100456", "msg": "m1", "text": "hello"}
    receiver  {"type": "message", "from": "482913", "name": "Front desk", "msg": "m1", "text": "hello"}
    receiver  {"type": "received", "to": "482913", "msg": "m1"}
    sender    {"type": "received", "from": "100456", "msg": "m1"}

`msg` is chosen by the sender. A message is delivered when the receiving client
says so, not when the server has passed it on. A client that sees the same
`msg` from the same person twice confirms it again and shows it once. Text is at
most 4000 bytes.

If nobody is there, the server does not keep the message:

    server  {"type": "waiting", "to": "100456", "msg": "m1"}
    server  {"type": "ready", "number": "100456"}

It remembers, in memory, only that this device has something for that number. It
sends a notification saying who wrote, without any text, and says `ready` when
the number comes online. The client then sends its waiting messages again.
Closing the chat sends `{"type": "forget", "to": "100456"}`, and the server
drops even that.

`{"type": "typing", "to": "100456"}` is passed on and never answered.

Closing a chat is local. The other side is not told.

## Files

    sender    {"type": "file-offer", "to": "100456", "file": "f1", "name": "report.pdf", "size": 1048576, "pub": "..."}
    receiver  {"type": "file-accept", "to": "482913", "file": "f1", "pub": "..."}
    server    {"type": "file-go", "file": "f1", "token": "..."}        to both

An offer waits for an offline receiver the way a message does. Either side can
send `file-cancel` at any time, and closing the chat does so.

After `file-go` each side opens `/file` and sends its token as the first
message. The token works once and for one minute. What follows is binary
messages of at most 64 KiB. The server reads one only when it has passed on the
previous one, so a slow receiver slows the sender down and nothing piles up.

Each side makes a new X25519 key pair per file, with `pub` the public half. The
pieces are encrypted with AES-256-GCM under a key derived from both, numbered,
and the last one marked, so that missing, swapped or cut off pieces are noticed.

The server cannot read what passes through. It does hand over the public keys,
though, so a server that set out to could put itself in between. The client must
not claim more than that.

## The outside line

Somebody with a SIP account at a provider can attach it to their number:

    client  {"type": "line-set", "id": 6, "account": "\"Jan\" <sip:1001:secret@provider.example;transport=tcp>"}
    server  {"type": "ok", "re": 6}
    server  {"type": "line", "address": "sip:1001@provider.example", "state": "registered"}

    client  {"type": "line-remove", "id": 7}

`state` is `registering`, `registered` or `failed`, with the provider's words in
`detail`.

The line is written the way baresip writes it, which people can paste from a
softphone. The server stores it with the account, encrypted, because a SIP
provider needs the password itself. It is never sent back to the client. A
number has at most one line for now.

The line belongs to the number, so it moves along to another device. The server
registers it while the device is connected or can be woken by a notification, as
now. Otherwise callers would hear ringing that nobody can answer.

An outside call is an ordinary call with `via` added:

    {"type": "call", "id": 8, "to": "+31201234567", "via": "line"}
    {"type": "incoming", "call": "d410", "from": "+31612345678", "via": "line"}

`via` is never guessed. Six digits can be a local telephone number too, so the
client asks or shows which one it is going to use. The call is on the user's
own account and at their own cost. Keypad tones are
`{"type": "digits", "call": "d410", "digits": "1#"}`.

Outside calls are encrypted as far as the server and no further, and the client
shows that.

### What has to be guarded

A line makes the server connect to an address somebody typed in. It therefore:

- refuses loopback, private and link local addresses, judged on the address the
  name resolves to and not on the name. An administrator with a PBX on their own
  network can allow it with a flag
- tries a wrong password three times and then waits, as it does now
- limits how often a line can be changed
- writes no SIP traffic to the log. The trace in the page shows only that
  user's own line

## Inside the server

A call has two ends, and the core sees only this:

    type End interface {
        Ring(from Caller)
        Answered(codec Codec)
        Audio(frame []byte)
        Digits(digits string)
        Ended(reason Reason)
    }

A number is one kind of end and an outside line is the
other. The line uses today's `internal/sip`, `internal/sdp`, `internal/rtp` and
`internal/baresip`. Nothing else may import those. `internal/switchboard`
disappears.

A server started with `-outside=false` has no lines and opens no UDP ports.

## What the server stores

    number, email address, hash of the key, name, created, the day it was last seen
    the id of the device it is logged in on, and its notification subscription
    the numbers it has blocked
    the outside line, if there is one

All of it is encrypted on disk and goes when the account is deleted. The email
address can then be used for a new number. Contacts, presence, messages, calls
and files are not stored.

## Error codes

    login       unknown number or wrong key
    code        wrong or expired code, with the attempts left in left
    mail        the mail could not be sent
    elsewhere   the account is in use on another device
    limit       too often, try again later
    full        the server has no room for another account
    version     the client has to reload
    number      there is no such number
    busy        you are in a call already
    no-call     that call is over
    no-line     there is no outside line, or it is not registered
    line        the SIP account cannot be used, with the reason in text
    invalid     the message is not one this protocol has
    failed      something went wrong on the server

## Decided for now

- Calls and messages are not encrypted end to end yet. The server does not keep
  or log them, but it could read them, and the client must not suggest
  otherwise. They can be encrypted the way files are once the rest works.
- `number` tells a caller that a number does not exist, because a typing error
  deserves a clear answer. The server limits how many unknown numbers one
  account may try.
- Getting a number back by email keeps the outside line. Whoever can read
  somebody's mail can therefore also call at their cost. Losing the line with
  every lost device would be worse for everybody else.
