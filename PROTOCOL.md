# The websip protocol

This is what the client in `web` and `internal/core` speak. SIP stays at one
edge, as the way to reach the telephone network through somebody's own provider.

    browser --+                    +-- browser
              +-- WebSocket: core -+
    browser --+                    +-- SIP client -- provider -- telephone network

Two rules keep it simple:

- The core knows accounts and calls, between two people or in a group. It knows nothing
  about SIP, and everything between websip users works with no SIP in sight.
- The server passes things on. Message text and file contents are never
  stored, logged or traced.

## Accounts

An account has a **number**, a **username**, an **email address** that was
confirmed, and is logged in on one or more **devices**.

The number is nine digits. The first three are the server it is on, which
`-server-id` sets, and the other six are random. It is what an account is called
in this protocol, it never changes, and a client does not show it to anybody.

The username is what people see and what they give each other. It has 3 to 20
characters: the letters a to z, digits, `-` and `_`, beginning with a letter.
Capitals make no difference. No two accounts on a server have the same one, and
it can be changed. Because contacts, blocks and chats go by number, that changes
nothing for anybody else.

An email address has one account. It is there to get the account and to log in on
another device, and nobody but its owner is ever shown it.

A device is one browser or app, with a random id it made itself. Each has a
**key** of its own: 144 random bits that the server hands out once. The server
keeps only a SHA-256 hash of it. That is enough for a key this long, and it means
the state file holds nothing one can log in here with.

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

    server  {"type": "hello", "version": 5, "server": "100", "audio": {"frameMs": 20, "bitrate": 24000}, "lines": true, "maxFile": 1073741824, "maxGroupFile": 104857600, "fileRate": 1000000}

    client  {"type": "login", "id": 1, "number": "100482913", "key": "...", "device": "9f2c..."}
    server  {"type": "ok", "re": 1, "username": "mara", "email": "mara@example.com", "line": null, "call": null,
             "blocked": [{"number": "100100789", "username": "spammer"}],
             "devices": [{"device": "5b1d...", "label": "Firefox on Linux", "seen": "2026-12-13", "here": true}]}

`server` is what the numbers here begin with. `lines` is whether this server has
outside lines, `maxFile` the largest file it passes on in bytes, or 0 if it
passes on none, `maxGroupFile` the same for a group, and `fileRate` how fast it does that in bits per second, or 0
for no limit.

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

    {"call": "c81f", "state": "up", "number": "100100456", "username": "jan", "incoming": false}

An incoming call that is still ringing comes as `incoming`, after the answer.

### Confirming an email address

    client  {"type": "email", "id": 1, "email": "mara@example.com", "device": "9f2c..."}
    server  {"type": "ok", "re": 1}

    client  {"type": "confirm", "id": 2, "email": "mara@example.com", "code": "KTRWMB", "device": "9f2c...", "label": "Firefox on Linux"}
    server  {"type": "error", "re": 2, "code": "no-username", "text": "..."}

    client  {"type": "confirm", "id": 3, ..., "username": "mara"}
    server  {"type": "ok", "re": 3, "new": true, "number": "100482913", "username": "mara", "key": "Vzg-9oHG...", ...}

`email` sends a code to the address. The answer is the same whether or not the
address has an account, so that nobody can find out who is here. `ok` means that
the mail was handed over, not that it arrived.

The code is six letters, A to Z, in either case. They are letters so that nobody
takes the code for a number of any kind. The mail has the code and no link, because a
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
the address has an account already the device is added to it, `new` is false, and
a `username` that came along is ignored. Otherwise the client has to come with
one. Without it the answer is `no-username`, and `username-taken` if somebody has
it. Neither uses up the code or an attempt. The account is on disk before the key
is sent.

`label` is what the device calls itself, for its owner to know it by.

Requests for a code are limited per email address and per network address, and
so are new accounts per network address. Email addresses are compared without
regard to case.

### Several devices

An account can be logged in on 10 devices at once. One more logs out the one that
was used the longest ago. They are equals, and each has its own connection:

- Messages, and the copies of what was sent from another device, go to all that
  are connected. What is sent from one device is told to the others:
  `{"type": "sent", "to": "100100456", "username": "jan", "msg": "m1", "text": "hello"}`
- A call rings on all of them, and is only ever on one. The device that answers
  has it, and for the others it ends with the reason `elsewhere`. Audio goes to
  and comes from that device only.
- A file is offered to all of them, and goes to one at most. The device that
  accepts gets it, and the others hear `file-cancel` with the reason `elsewhere`.
- Contacts and open chats stay on the device they are on. The server has neither.

When anything about the account changes, the other devices get it as `login`
would give it: `{"type": "account", "username": "mara", "email": ..., "blocked": ..., "devices": ...}`.

    {"type": "device-remove", "id": 2, "device": "5b1d..."}     logs one out, this one too
    {"type": "delete", "id": 3, "key": "..."}                   the account and all that goes with it

`device` is the name from the list, and not the id the device gave itself. The
id lets whoever has it arrange its notifications, so it is never shown. The key
of a device that was logged out no longer works, and it needs a code to log in
again.

### The username

    client  {"type": "username", "id": 4, "username": "mara_w"}
    server  {"type": "ok", "re": 4, "username": "mara_w"}

The old one is free from then on, also for somebody else. Those who can see that
this account is online are told at once:

    server  {"type": "username", "number": "100482913", "username": "mara_w"}

Everybody else finds out when they next see or hear from it: `presence` with
`online`, `incoming`, `message`, `file-offer` and `sent` all have the `username`
that goes with the number. An account can change it five times a day.

### The telephone book

People know a username and the protocol wants a number, so a client asks:

    client  {"type": "lookup", "id": 5, "who": "jan"}
    server  {"type": "ok", "re": 5, "number": "100100456", "username": "jan"}

`who` is a username or a number, and has to be all of it. There is no list and no
search, because who is here is nobody's business. Looking for somebody who does
not exist gives the error `number`, and is limited per account together with
calling and writing to them. `watch` says nothing about numbers it does not know,
or whose owner does not have this account as a contact: with six random digits
it would otherwise be a way to collect all usernames.

### Changing the email address

Once logged in, the same two messages give the account another address:

    client  {"type": "email", "id": 4, "email": "mara@new.example.com"}
    server  {"type": "ok", "re": 4}

    client  {"type": "confirm", "id": 5, "email": "mara@new.example.com", "code": "PLDQXA"}
    server  {"type": "ok", "re": 5, "email": "mara@new.example.com"}

The code goes to the new address. `device` is left out, since the server knows
which one is logged in. Everything else stays as it is, and the old address is
free for another account.

An address that has an account of its own gives the error `taken`. That is said
only after the right code, so to somebody who can read its mail. `email` itself
answers `ok` as always.

The old address gets a mail that says it was changed. It cannot undo it: whoever
has the device logged in can change it back there.

### Blocking

    {"type": "block", "id": 6, "number": "100100789"}
    {"type": "unblock", "id": 7, "number": "100100789"}

Anybody who knows a username can call and write to whoever has it, as with a
telephone, until they are blocked. Somebody who is blocked is not told. To them the other
is offline: calls end with `no-answer` after the usual time, and messages go on
waiting. The blocked person causes no notifications.

The server keeps the list, because it has to act on it when the device is not
there. `login` returns it as `blocked`. It goes by number, so another
username does not get around it. It does not work on callers from outside.

## Presence

An account is online when one of its devices is connected. Being reachable by push
notification does not count. Whoever has not been mentioned is offline.

    client  {"type": "watch", "numbers": ["100100123", "100100456"]}
    server  {"type": "presence", "number": "100100123", "online": true, "username": "dmitri"}

`watch` is the whole contact list, sent after logging in and when it changes.
The server holds it in memory while the device is connected, for at most 1000
numbers. Somebody who is blocked always sees the other as offline.

Presence is only shown to people who have each other in their lists. Anybody
else appears offline, with no way to tell the difference. Otherwise a script
could follow when everybody on the server is awake.

## Calls

An account has one call at a time, on one of its devices.

    caller  {"type": "call", "id": 4, "to": "100100456"}
    server  {"type": "ok", "re": 4, "call": "c81f"}

    callee  {"type": "incoming", "call": "c81f", "from": "100482913", "username": "mara"}
    callee  {"type": "answer", "id": 9, "call": "c81f"}

    caller  {"type": "call-state", "call": "c81f", "state": "ringing"}
    both    {"type": "call-state", "call": "c81f", "state": "up", "codec": "opus", "muted": false}
    either  {"type": "mute", "call": "c81f", "muted": true}
    either  {"type": "hangup", "id": 5, "call": "c81f"}
    both    {"type": "call-state", "call": "c81f", "state": "ended", "reason": "hangup"}

`state` is `ringing`, `up` or `ended`. `reason` is `hangup`, `declined`, `busy`,
`no-answer`, `elsewhere` (answered on another device) or `failed` (a connection was lost).

`{"type": "decline", "id": 6, "call": "c81f"}` declines. Every incoming call
also sends a notification, because a device that is connected may still be
asleep. The notification has the id of the call, so that one that arrives late
does not ring for a call that was answered already. A call rings for 30 seconds and then ends with `no-answer`. A device that
logs in during that time gets `incoming` as usual.

The caller sees `ringing` whether or not anybody is there. Saying more would
tell strangers, and people who are blocked, who is online.

A client that is muted sends no audio, and neither does one where nobody speaks.
To tell them apart it says with `mute` when that changes. It is passed on and
never answered. `muted` in `up`, and in the `call` that comes with `login`, is
whether the other side is muted. A client that logs in during a call sends its
own again, because it may have been reloaded. Outside lines have none of this.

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

Between websip users a client sends nothing while nobody speaks into it. It skips
no sequence numbers then, so that silence is not taken for loss. When a sound
comes it sends the three frames from before it as well, and it goes on for half a
second after the last one. The other client fills the pause with a very soft noise,
well below the quietest of what it last received, so that the call does not sound
lost. On an outside line it sends all the time, because the
telephone network may take silence for a call that was lost, and keypad tones
travel in the place of audio.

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

    sender    {"type": "message", "to": "100100456", "msg": "m1", "text": "hello"}
    receiver  {"type": "message", "from": "100482913", "username": "mara", "msg": "m1", "text": "hello"}
    receiver  {"type": "received", "to": "100482913", "msg": "m1"}
    sender    {"type": "received", "from": "100100456", "msg": "m1"}

`msg` is chosen by the sender. A message is delivered when the receiving client
says so, not when the server has passed it on. A client that sees the same
`msg` from the same person twice confirms it again and shows it once. Text is at
most 4000 bytes. With an `id` a `message` is answered like anything else, and
`ok` then only says that it was understood.

If nobody is there, the server does not keep the message:

    server  {"type": "waiting", "to": "100100456", "msg": "m1"}
    server  {"type": "ready", "number": "100100456"}

It remembers, in memory, only that this device has something for that number. It
sends a notification saying who wrote, without any text, and says `ready` when
the number comes online. The client then sends its waiting messages again. That
is one notification for all that is waiting, and not one for each message.

A connection can be dead for a while before anybody notices. If it ends with
messages that were passed on and not confirmed, they count as waiting too. So on
`ready`, and after logging in, a client sends again everything that has not been
confirmed, and not only what was answered with `waiting`.

Closing the chat sends `{"type": "forget", "to": "100100456"}`, and the server
drops even that.

`{"type": "typing", "to": "100100456"}` is passed on and never answered.

Closing a chat is local. The other side is not told.

## Groups

A chat can have up to 8 people. The server keeps no groups: everything that is
sent in one carries the list of who is in it, and the devices keep that.
[GROUPS.md](GROUPS.md) says why.

    {"id": "g7Qx...", "pub": "...", "version": 3, "owner": "100482913",
     "name": "Friday layout", "members": ["100482913", "100100456", "100100789"], "sig": "..."}

Whoever starts a group makes an ECDSA P-256 key pair for it and signs each list.
`pub` is the public key as 65 bytes, beginning with 4, `id` the SHA-256 of those,
and `sig` the signature as `r` and `s` of 32 bytes each, over the SHA-256 of these
lines, with a line feed between them and none at the end:

    websip group
    the id
    the version
    the owner
    the members, with commas between them
    the name, or nothing

All three are unpadded base64url. The owner is one of the members, and nobody is
in the list twice. The name is left out if there is none. It has at most 40
characters, and no control characters, line separators or characters that turn
the direction of text. The server refuses anything else as `invalid`, but it
cannot tell that a list is an old one. A client keeps the one with the highest
version, if the owner is the same, and ignores what comes from somebody who is
not on it.

    sender    {"type": "message", "id": 8, "msg": "m1", "text": "hello",
               "numbers": ["100100456", "100100789"], "group": {...}}
    server    {"type": "ok", "re": 8, "gone": []}
    receiver  {"type": "message", "from": "100482913", "username": "mara", "msg": "m1", "text": "hello",
               "group": {...}, "usernames": [...]}

`numbers` is who it is for, which can be some of the members when it is sent
again. `gone` is who of them has no account any more. `usernames` are those of
`members`, in the same order, with an empty one for who is gone. Each receiver
confirms with `received`, and `waiting` and `ready` come for each person, as in a
chat between two. The other devices of the sender get the same message, with
their own number as `from`.

    {"type": "group-list", "id": 9, "msg": "m2", "numbers": [...], "group": {...}}
    {"type": "typing", "numbers": [...], "group": {"id": "g7Qx..."}}
    {"type": "group-leave", "numbers": [...], "group": {"id": "g7Qx..."}}

`group-list` is a new list, and only the owner can send it. It travels like a
message, and `numbers` can have people who are not on it, because somebody who
was removed has to hear of that. The other two are passed on with `from` to
whoever is there, and never answered. `group-leave` goes to the sender's other
devices too.

A message in a group counts as one. Members who do not exist count as unknown
numbers, once for each list. Blocking works on people: what somebody writes in a
group does not reach those who blocked them.

### Files in a group

    sender    {"type": "file-offer", "id": 10, "file": "f1", "name": "menu.pdf", "size": 1048576, "pub": "...",
               "numbers": ["100100456", "100100789"], "group": {...}}
    server    {"type": "ok", "re": 10, "gone": []}

Everybody in `numbers` gets the offer, and accepts or cancels it as described under
[Files](#files), with the sender in `to`. From there on it is a transfer between two, with
its own keys on the side of the receiver and its own encryption. `numbers` can be some
of them when the offer is sent again, also with `known`. They get it
[one after the other](#taking-turns).

### Calls in a group

    caller  {"type": "call", "id": 4, "numbers": ["100100456", "100100789"], "group": {...}}
    server  {"type": "ok", "re": 4, "call": "c81f", "slot": 0}

    all     {"type": "group-call", "call": "c81f", "from": "100482913", "username": "mara",
             "group": {...}, "usernames": [...],
             "people": [{"number": "100482913", "slot": 0, "muted": false}],
             "ringing": ["100100456", "100100789"]}

    member  {"type": "join", "id": 9, "call": "c81f"}
    server  {"type": "ok", "re": 9, "call": "c81f", "slot": 1}

    all     {"type": "group-call", "call": "c81f", "group": {"id": "g7Qx..."}, "over": true, "reason": "hangup"}

`group-call` is how the call is now. It goes to everybody in the group, in the
call or not, each time somebody comes, goes or stops being rung for, and to a
device that logs in. `from` is who started the call, and `seconds` how long ago
the second person came in. It rings for whoever is in `ringing`, for 30 seconds.
Everybody else can still come in with `join`. Somebody who is in another call is
not rung for.

`hangup` is leaving the call and `decline` stops it ringing for that account. The
call is over when one person is left and it rings for nobody. `reason` is
`hangup`, `no-answer`, `declined`, `failed`, or `removed` for somebody who is not
in the group any more. A `call` in a group that has one already joins that one.

`mute` is passed on with the `number` of who it is. `call` in the answer to
`login` is `{"call": "c81f", "group": "g7Qx...", "state": "up"}`, and a
`group-call` follows. Somebody whose connection is lost has 20 seconds to come back.

Whoever blocked the caller hears nothing of the call, and for the others it
rings for them. A newer list that comes by during a call counts from then on:
somebody who was added can join, and somebody who was removed is taken out.

A client sends audio as in a call between two. What it gets says who it is from:

    byte  0     6
    byte  1     the slot of whoever is talking
    bytes 2-5   sequence number, big endian
    bytes 6..   Opus

A slot is given out on joining, and on coming back after a lost connection, and is
not used again soon. The queue for a slow connection is kept for each slot, so
that one voice does not push out another. Delay is not measured in a group.

## Files

    sender    {"type": "file-offer", "to": "100100456", "file": "f1", "name": "report.pdf", "size": 1048576, "pub": "..."}
    receiver  {"type": "file-offer", "from": "100482913", "username": "mara", "file": "f1", ...}
    receiver  {"type": "file-accept", "to": "100482913", "file": "f1", "pub": "..."}
    sender    {"type": "file-accept", "from": "100100456", "file": "f1", "pub": "..."}
    both      {"type": "file-go", "with": "...", "file": "f1", "token": "..."}

An offer travels like a message, with the file id as its `msg`: it is confirmed
with `received`, waits for an offline receiver, and is sent again until it is
confirmed. The server has the open offers in memory, and forgets those of a
sender whose connection ends. After logging in the sender therefore repeats each
offer that was confirmed and not yet accepted, with `"known": true`, which is not
passed on. Accepting while the sender is not there gives the error `away`.

Either side can send `file-cancel` at any time, and closing the chat does so. The
other side is told, and both are when a file fails:

    {"type": "file-cancel", "from": "100482913", "file": "f1", "reason": "cancelled"}

`reason` is `cancelled`, `failed`, or `elsewhere` when another device accepted it.

After `file-go` each side opens `/file` and sends its token as the first
message. The token works once and for one minute. What follows is binary
messages of at most 4 KiB, so that a call never has to wait long for one. The server reads one only when it has passed on the
previous one, so a slow receiver slows the sender down and nothing piles up. It
passes on no more than the size that was offered. When the receiver has it all it
sends the text `done`, and the server closes both connections with `done` as the
reason. Any other end is a failure.

Each side makes a new X25519 key pair per file, with `pub` the public half in
unpadded base64url. The key is HKDF-SHA256 of the shared secret, with both public
halves as the salt, the sender's first, and `websip file ` and the file id as the
info. Every piece has 4080 bytes of the file, except the last, and is encrypted
with AES-256-GCM. The nonce is 12 bytes: 1 for the last piece or else 0, seven
zeros, and the number of the piece, big endian. A missing, swapped or cut off
piece then does not decrypt. An empty file is one empty piece.

The server cannot read what passes through. It does hand over the public keys,
though, so a server that set out to could put itself in between. The client must
not claim more than that.

### Taking turns

A file that is offered to a group goes to one person at a time. Whoever accepts it
while somebody else is getting it waits for their turn, in the order of accepting.
Each file has a queue of its own, so another file does not wait, and neither does
one between two people.

    receiver  {"type": "ok", "re": 4, "queued": true}
    sender    {"type": "file-accept", "from": "100100789", "file": "f1", "pub": "...", "queued": true}

When it is their turn the sender gets `file-accept` once more, without `queued`, and
both get `file-go`. Somebody who is not connected at that moment is passed over and
keeps their place for a minute. After that the file ends with `failed`. `queued` in
the answer to `login` is what still waits for this device or from it, as a list of
`{"from": ..., "to": ..., "file": ...}`, so that a client knows what has ended while
it was away.

## The outside line

Somebody with a SIP account at a provider can attach it to their account:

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
same as `line`. An account has at most one line for now.

The line belongs to the account, so it is there on every device. The server
registers it while one of them is connected or can be woken by a notification, as
now. Otherwise callers would hear ringing that nobody can answer.

An outside call is an ordinary call with `via` added:

    {"type": "call", "id": 8, "to": "+31201234567", "via": "line"}
    {"type": "incoming", "call": "d410", "from": "+31612345678", "via": "line"}

`via` is never guessed. Nine digits can be a telephone number too, so the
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
network says, so it can look like the number of an account. Only `via` tells them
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

    number, username, email address, created
    for each device its id, the hash of its key, what it calls itself, the day it last
    logged in, and its notification subscription
    the numbers it has blocked
    the outside line, if there is one

Only the server can read the file it is in, and all of it goes when the account is
deleted. The email
address and the username can then be used for a new account. Contacts, presence, messages, calls
and files are not stored.

## Error codes

    login       unknown number or wrong key
    code        wrong or expired code, with the attempts left in left
    mail        the mail could not be sent
    taken       that email address has an account of its own
    no-username     this would be a new account, and needs a username
    username-taken  somebody has that username
    limit       too often, try again later
    full        the server has no room for another account
    version     the client has to reload
    number      there is nobody by that username or number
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
- `number` tells a caller that somebody does not exist, because a typing error
  deserves a clear answer. The server limits how many unknown people one
  account may try.
- Logging in on another device by email keeps the outside line. Whoever can read
  somebody's mail can therefore also call at their cost. Losing the line with
  every lost device would be worse for everybody else.
