# The websip protocol

This is what the client in `web` and `internal/core` speak. SIP stays at one
edge, as the way to reach the telephone network through somebody's own provider.

    browser --+                    +-- browser
              +-- WebSocket: core -+
    browser --+                    +-- SIP client -- provider -- telephone network

Two rules keep it simple:

- The core knows numbers and calls between two ends. It knows nothing
  about SIP, and everything between websip users works with no SIP in sight.
- The server passes things on. Message text and file contents are never
  stored, logged or traced.

## Numbers

An account is a six digit **number**, an **email address** that was confirmed,
and a **key**, 144 random bits that the server hands out once. The server keeps
only a SHA-256 hash of the key. That is enough for a key this long, and it means
the state file holds nothing one can log in here with.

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

    server  {"type": "hello", "version": 2, "audio": {"frameMs": 20, "bitrate": 24000}, "lines": true, "maxFile": 1073741824}

    client  {"type": "login", "id": 1, "number": "482913", "key": "...", "device": "9f2c..."}
    server  {"type": "ok", "re": 1, "email": "mara@example.com", "name": "Front desk", "line": null, "call": null, "blocked": []}

`lines` is whether this server has outside lines, and `maxFile` the largest file
it passes on in bytes, or 0 if it passes on none.

A device without a key gets one by confirming an email address, described
below. Nothing but `login`, `email` and `confirm` is accepted before logging in,
and `login` is not accepted after it.

The key is never in a URL, where it would end up in an access log. Failed logins
are limited per network address, and an unknown number gets the same answer as a
wrong key. They are not limited per number: the key is too long to guess, and
such a limit would let anybody lock somebody else out.

A device that logs in while it still has an older connection replaces it. That
is what a phone changing networks looks like, and also a second window of the
same browser. The old connection is closed with the reason `logged in again`, and
a client that sees that does not come back by itself. `call` is then the call it was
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

### Changing the email address

Once logged in, the same two messages give the number another address:

    client  {"type": "email", "id": 4, "email": "mara@new.example.com"}
    server  {"type": "ok", "re": 4}

    client  {"type": "confirm", "id": 5, "email": "mara@new.example.com", "code": "PLDQXA"}
    server  {"type": "ok", "re": 5, "email": "mara@new.example.com"}

The code goes to the new address. `device` is left out, since the server knows
which one is logged in. Number, key and everything else stay as they are, and
the old address is free for another number.

An address that has a number of its own gives the error `taken`. That is said
only after the right code, so to somebody who can read its mail. `email` itself
answers `ok` as always.

The old address gets a mail that says it was changed. It cannot undo it: whoever
has the device logged in can change it back there.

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

Every binary frame is one piece of audio:

    byte  0     1 Opus, 2 G.711 mu-law, 3 G.711 A-law, 4 and 5 see below
    bytes 1-4   sequence number, big endian
    bytes 5..   the payload

Between websip users it is always Opus, wideband, and the server passes it from
one WebSocket to the other without looking inside. G.711 only occurs on outside
calls, and the browser converts it. Audio that a slow connection cannot take is
dropped and never queued, so that delay cannot build up.

Numbering may start again after an `up`, since a client that was reloaded does
not know where it was.

### Delay

Between websip users a client can measure how long the way to the other side is.
It sends a frame of type 4 with a number of its own choosing in bytes 1-4 and no
payload, and the other client sends the same number straight back as type 5. The
server passes both on in line with the audio, so that they wait where the audio
waits, and looks at neither. One with a payload is dropped.

The client asks every two seconds. The delay it shows is half of the middle one
of the last five round trips, plus one frame, what is waiting in its jitter
buffer, and what the browser says the way to the speaker takes. The way from the
microphone is not in it, because no browser tells. So it is an estimate, and the
real delay is a little longer. An outside line has no other client to answer, and
shows no delay.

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
most 4000 bytes. With an `id` a `message` is answered like anything else, and
`ok` then only says that it was understood.

If nobody is there, the server does not keep the message:

    server  {"type": "waiting", "to": "100456", "msg": "m1"}
    server  {"type": "ready", "number": "100456"}

It remembers, in memory, only that this device has something for that number. It
sends a notification saying who wrote, without any text, and says `ready` when
the number comes online. The client then sends its waiting messages again. That
is one notification for all that is waiting, and not one for each message.

A connection can be dead for a while before anybody notices. If it ends with
messages that were passed on and not confirmed, they count as waiting too. So on
`ready`, and after logging in, a client sends again everything that has not been
confirmed, and not only what was answered with `waiting`.

Closing the chat sends `{"type": "forget", "to": "100456"}`, and the server
drops even that.

`{"type": "typing", "to": "100456"}` is passed on and never answered.

Closing a chat is local. The other side is not told.

## Files

    sender    {"type": "file-offer", "to": "100456", "file": "f1", "name": "report.pdf", "size": 1048576, "pub": "..."}
    receiver  {"type": "file-offer", "from": "482913", "who": "Front desk", "file": "f1", ...}
    receiver  {"type": "file-accept", "to": "482913", "file": "f1", "pub": "..."}
    sender    {"type": "file-accept", "from": "100456", "file": "f1", "pub": "..."}
    both      {"type": "file-go", "with": "...", "file": "f1", "token": "..."}

An offer travels like a message, with the file id as its `msg`: it is confirmed
with `received`, waits for an offline receiver, and is sent again until it is
confirmed. The server has the open offers in memory, and forgets those of a
sender whose connection ends. After logging in the sender therefore repeats each
offer that was confirmed and not yet accepted, with `"known": true`, which is not
passed on. Accepting while the sender is not there gives the error `away`.

Either side can send `file-cancel` at any time, and closing the chat does so. The
other side is told, and both are when a file fails:

    {"type": "file-cancel", "from": "482913", "file": "f1", "reason": "cancelled"}

`reason` is `cancelled` or `failed`.

After `file-go` each side opens `/file` and sends its token as the first
message. The token works once and for one minute. What follows is binary
messages of at most 64 KiB. The server reads one only when it has passed on the
previous one, so a slow receiver slows the sender down and nothing piles up. It
passes on no more than the size that was offered. When the receiver has it all it
sends the text `done`, and the server closes both connections with `done` as the
reason. Any other end is a failure.

Each side makes a new X25519 key pair per file, with `pub` the public half in
unpadded base64url. The key is HKDF-SHA256 of the shared secret, with both public
halves as the salt, the sender's first, and `websip file ` and the file id as the
info. Every piece has 65520 bytes of the file, except the last, and is encrypted
with AES-256-GCM. The nonce is 12 bytes: 1 for the last piece or else 0, seven
zeros, and the number of the piece, big endian. A missing, swapped or cut off
piece then does not decrypt. An empty file is one empty piece.

The server cannot read what passes through. It does hand over the public keys,
though, so a server that set out to could put itself in between. The client must
not claim more than that.

## The outside line

Somebody with a SIP account at a provider can attach it to their number:

    client  {"type": "line-set", "id": 6, "account": "\"Jan\" <sip:1001@provider.example;transport=tcp>", "password": "secret"}
    server  {"type": "ok", "re": 6, "address": "sip:1001@provider.example"}
    server  {"type": "line", "address": "sip:1001@provider.example", "state": "registered", "account": {...}}

    client  {"type": "line-remove", "id": 7}

`state` is `registering`, `registered` or `failed`, with the provider's words in
`detail`. A line with `regint=0` only calls out. It does not register, and is
`outbound`. Registering again now and then is not reported.

The line is written the way baresip writes it. The password can be in there too,
but beside it there is no need to quote anything. The server stores both with the
account, and not as a hash, because a SIP provider needs the password itself. It is never
sent back. `account` has the rest, for a form to change it with: `server`, `port`,
`user`, `login`, `transport` and `incoming`. `login` (and `confirm`) returns the
same as `line`. A number has at most one line for now.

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

`codec` in `up` is what the client has to send from then on. There can be sound
before anybody answers, such as the ringing of the network itself or the reason
why a call will not go through. The caller then gets `ringing` once more, and
stops making a ringing tone of its own:

    {"type": "call-state", "call": "d410", "state": "ringing", "early": true, "codec": "pcma"}

How long an outgoing call rings is up to the provider. If it fails, `detail` has
what the provider said. The number of an outside caller is whatever the telephone
network says, so it can look like somebody's websip number. Only `via` tells them
apart.

Outside calls are encrypted as far as the server and no further, and the client
shows that.

### What has to be guarded

A line makes the server connect to an address somebody typed in. It therefore:

- refuses loopback, private and link local addresses, judged on the address the
  name resolves to and not on the name. An administrator with a PBX on their own
  network can allow it with `-outside-local`. The same goes for where the
  other side wants its audio
- does not ask a provider again within a minute after it refused a password
- limits how often a line can be changed
- writes no SIP traffic to the log

## Inside the server

`internal/core` sees an outside line through two small interfaces in `line.go`:
`Line`, which can dial and be closed, and `Outside`, the far side of one call,
which can be answered, hung up and sent audio and keypad tones. What happens
comes back through `LineOwner`. Nothing in them waits, since the core uses them
while holding its lock.

`internal/outside` implements them with `internal/sip`, `internal/sdp`,
`internal/rtp` and `internal/baresip`. Once the telephone at `/` is gone nothing
else imports those, and `internal/phone` and `internal/switchboard` disappear.

A server started with `-outside=false` has no such lines.

## What the server stores

    number, email address, hash of the key, name, created, the day it was last seen
    the id of the device it is logged in on, and its notification subscription
    the numbers it has blocked
    the outside line, if there is one

Only the server can read the file it is in, and all of it goes when the account is
deleted. The email
address can then be used for a new number. Contacts, presence, messages, calls
and files are not stored.

## Error codes

    login       unknown number or wrong key
    code        wrong or expired code, with the attempts left in left
    mail        the mail could not be sent
    taken       that email address has a number of its own
    elsewhere   the account is in use on another device
    limit       too often, try again later
    full        the server has no room for another account
    version     the client has to reload
    number      there is no such number
    busy        you are in a call already
    no-call     that call is over
    no-line     there is no outside line, or it is not registered
    away        the sender is not here now, and the file is with them
    no-file     that file is no longer on offer
    too-large   the file is larger than this server passes on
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
