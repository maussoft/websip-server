# Architectural goals

Websip is a telephone and messenger that anybody can host on one server and
anybody can use from a browser or an app. This document says what the
architecture is for. It covers websip-server and websip-client together, and
describes the target rather than today's code. The distance between the two is
listed under [Where we are now](#where-we-are-now).

**Every message is ephemeral.** Websip carries conversations and does not keep
them. Messages and call history are held only by the clients of the people in the chat, and
each client removes its copy when the chat is closed there. This is by design, for
all messages, with no setting to change it. [Goal
10](#10-every-message-is-ephemeral) says exactly what that means.

## The goals

### 1. Easy to run on a single server

Installing is adding an apt repository and installing one Debian package.
Upgrading is `apt upgrade`. The administrator supplies a domain name and a key
for Resend, which sends the mail; the package arranges the rest, including the service, its state
directory and the TLS certificate.

The server is one program, which hands out accounts, routes calls and serves the
client. There is no separate database, message broker or media server to
operate, and no need for a second machine.

*Met when:* a clean Debian machine with DNS pointing at it goes from nothing to
a first call in ten minutes, and an upgrade keeps all accounts and
registrations.

### 2. One client build for every platform

There is one client codebase and one build of its web assets. The server serves
it to browsers, and Wails wraps the same assets as an app for Windows, macOS,
Linux, iOS and Android. Each platform still gets its own package, but a feature
is written once. Native code is limited to what a webview cannot do, such as
the tray, microphone permission and being woken for an incoming call.

*Met when:* a new feature normally needs no platform-specific code, and the
browser version is never a lesser demo of the apps.

### 3. Everything a client needs runs over port 443

A client reaches the server on TCP port 443 only, so that it works from offices,
hotels and mobile networks that block everything else. Signalling, call audio,
messages and files all travel over a secure WebSocket. That is one transport to
build and test, and it works in every browser and webview we target.

This is a rule about clients. The server may use other ports towards telephone
providers.

*Met when:* calls, messages and file transfers all work from a network that
allows only outgoing TCP 443.

### 4. Standard protocols where possible

We prefer an existing standard to an invention, and where we do need something of
our own, such as the link between client and server, it is documented.

Calls to the telephone network are SIP with SDP and RTP. People bring their own
line: a SIP account at a provider of their choice, which they attach to their
account. Calls to ordinary phone numbers then go out over it, and calls to the
number the provider gave them ring in their client. The server has no line of its
own and sells no calls, so there is nothing to route, map or bill. Calls between
clients have no SIP in them and do not depend on any of this.

*Met when:* an account at any ordinary SIP provider can be attached by filling in
what the provider sent, and calls to and from ordinary phone numbers work with it.

### 5. Privacy friendly

The server knows as little as it can and keeps it for as short as it can. No
trackers, analytics or third-party assets. Files are never stored on the server,
and messages are held only by the clients, until the chat is closed (goal 10).
Who is in a group is not stored either: the server sees it pass by with each message,
and remembers it only for as long as a group call lasts.
What must be kept, such as accounts, is in one file that only the server can
read, and is deleted with the account. Backups of it are to be encrypted.
An email address is used for verification and recovery only, and is never shown to
other users.

*Met when:* we can list everything the server stores about a person on half a
page, and deleting an account removes all of it.

### 6. Easy onboarding

Enter an email address, confirm it, choose a username, and you can call and be
called. Nobody sees a SIP address, password or server setting unless they go
looking for one. Adding somebody is done by entering their username, which the
server looks up. A group is started by choosing people, and nobody has to accept
an invitation.

Behind a username is a number that never changes: three digits for the server and
six random ones. Everything goes by that number and no client shows it, so that a
username can be changed without anybody losing a contact.

An account is used on several devices at once by confirming the same email
address on each. A call rings on all of them and a file is offered to all of
them, and each goes to one device at most: the one that accepts it. Contacts and
chats are not shared between them, since the server has neither.

*Met when:* somebody who has never heard of SIP makes a first call within two
minutes, without help.

### 7. Abuse is prevented at the door

No account exists before its email address has been verified. Requests for
verification are rate limited per address and per network, and accounts have
limits on how much they can call and send. A group has at most eight people, so
that one message or call never reaches more than seven others, and each person
that a group call rings counts as a call.

Calls to the telephone network cost money, but never that of the administrator:
they only go over a line that somebody brought, at that person's cost. The server
does not know what a call costs, so a spending limit has to be set at the
provider, and the client says so where the line is attached. The password of a
line is never sent back to a client. An administrator can turn outside lines off.

*Met when:* a script cannot obtain accounts in bulk without controlling mailboxes
in bulk, and nobody can make a call at the cost of the administrator or of another
account.

### 8. High quality audio

Calls between our own clients use Opus, wideband or better, from end to end. The
server passes the audio on and never transcodes. Delay must not build up during
a call: after a hiccup the client drops late audio and catches up.

That holds for a group call as well. The server passes each voice on to everybody
else without mixing, and each client mixes what it receives. Nothing is sent
while somebody is silent, so a group call costs about as much as the one or two
people who are talking, and not more because the group is larger.

Calls to the telephone network use whatever codec the provider supports, with G.711
as the common denominator.

*Met when:* a call between two clients on a decent connection sounds clearly
better than an ordinary phone call, the delay at the end of an hour is the
same as at the start, and both are also true for eight people in a group.

### 9. Files are streamed, never stored

A file goes from sender to receiver while both are online. It streams through the
server, which passes it on piece by piece and never writes it to disk. Files are
encrypted end to end, so the server cannot read them, and are not limited in
size by the memory of either side or of the server. The receiver accepts before
anything is sent, and a slow receiver slows the sender down.

Closing the chat on either side cancels its transfers, including those still
waiting to start, and the part already received is discarded. A file that has
been received completely is never deleted by closing a chat, but the client
forgets about it: the list of files belongs to the chat and disappears with it.
No record is kept of which files were sent or received, or with whom.

In a group each person accepts a file or not, and gets it in a transfer of their
own. Those go one after the other, so that the sender's upload is not divided. The
client says beforehand how much there is to send when that is a lot.

If the receiver is offline, the transfer waits for them while the chat is open.
That is a consequence of not storing files, and the client should say so
plainly.

*Met when:* a file larger than either device's memory arrives intact, and the
server's disk has never seen a byte of it.

### 10. Every message is ephemeral

A chat is either open or closed. Messages and call history are held only
by the clients of the people in it, for as long as the chat is open, and are removed when it is
closed. This is by design.

Open and closed are states of the chat, not of a window or a screen. A chat
opens with a message or a call, in either direction, and stays open until the
user closes it. Looking at another chat, going back to the contact list or
minimising the app does not close it. Each client has its own state and removes
its own copy, so one side may still have the chat open after the other has
closed it. Opening a chat with the same person again starts empty.

A group is a chat with up to eight people, and as ephemeral as any other. The
server does not know it: who is in it is held by the clients too. Closing a
group also leaves it, and the others are told, because otherwise every message
between them would open it again. Only whoever started the group can add and
remove people and change its name, and only until they close it or reload the
page. [GROUPS.md](GROUPS.md) says how this works.

Calls are part of the chat. A call, answered or missed, opens a chat if there is
none yet and is shown in it, so a missed call stays visible until that chat is
closed. The client keeps no call history outside the chats.

A running call is shown as a bar in its chat, not as a screen of its own, so
that people can read, type and send files while they talk. An incoming call uses
the same bar, with buttons to answer or decline, in the chat that it opens.
Closing the chat ends the call, or declines it if it is still ringing, and the
client says so before closing. A group call rings for everybody in the group and
can be joined for as long as it lasts. Leaving it does not end it for the others.

The client lists the open chats above the other contacts, so that people can see
which conversations still exist, and every open chat has a clear action to close
it.

The server only passes messages on. It never stores them, and they do not appear
in its logs or traces. The client holds them in memory and does not write them
to disk, so that a crash leaves nothing behind either. Quitting or reloading the
client closes all its chats. There is no history of messages, calls or files,
and no search, backup or sync to another device, and a removed message cannot be
recovered by anyone, including the administrator.

People can save an open chat as a text file. That is something they do
themselves, for one chat at a time, and the client never does it by itself or
suggests it. The file is theirs from then on: the client does not know of it
afterwards, and closing the chat does not remove it. The other person is not
told, as they would not be of a copy or a screenshot.

A message to somebody who is offline waits in the sender's open chat, and is
delivered once both are online. If the sender closes the chat first, the message
is gone and was never delivered. The client shows the difference between waiting
and delivered, and in a group who it is still waiting for, and warns before closing a chat with messages still waiting
wherever the platform allows it.

A push notification says that there is a message and who it is from, but never
contains its text, because the operating system may keep notifications.

The client tells people this in plain words, in an empty conversation and during
onboarding, so that nobody relies on websip to remember something. It must not
promise more than we can do: the other person can still copy text or take a
screenshot. A received file is different: it belongs to the receiver and stays
on their device after the chat is closed, until they delete it. A transfer still
in progress is cancelled, and the client says so before closing (goal 9).

*Met when:* after both sides have closed the chat, no trace of the message text
or of the calls is left on either device or on the server by anything we wrote,
and a new user can say what happens to their messages without having read this
document.

## Where the goals pull against each other

**WebSocket and audio quality.** A WebSocket runs over TCP, where one lost packet
holds up all the audio behind it. On a poor mobile connection that is audible as
stutter. We accept this for now, in exchange for a single transport that works
everywhere.

**Streaming through the server and peer to peer.** Files should ideally go
directly from one client to the other, but a WebSocket only connects a client to
a server. For now the server relays them, which costs it bandwidth: every file
passes through twice, once in and once out. File transfers must not disturb
calls, so they get their own connection and a bandwidth limit. In return, users
never see each other's IP address.

**Ephemeral messages and convenience.** People expect a messenger to remember.
Ours removes the conversation when the chat is closed, and on a phone the
operating system may close the app without asking. We accept that, including the
occasional waiting message that is lost. Keeping messages after the chat is
closed, even "just until they are delivered", is not a compromise we make.

**Verified email and privacy.** An email address identifies a person more than
anything else we hold.
*Proposal:* accept this as the price of goal 7, and keep no call data that it
could be tied to. We do not encrypt the stored address: the server has to read it
by itself, so the key would be on the same machine and protect nothing there.

**Standard SIP and end-to-end encryption.** A provider needs audio it can read, so
calls to the telephone network are encrypted only as far as the server. The
client must not suggest otherwise.

**Groups and a server that knows little.** A server that kept the groups could
let anybody manage them, and would know who talks to whom long after the
conversation. So the clients keep them, and a group can no longer be changed once
whoever started it is gone. Starting a new one with the same people is the way on.

## Where we are now

The messenger runs at ws.belfabriek.app since 13 December 2026. It replaced the
old telephone, and nothing of that was converted. Group chat and group calls
came later that day. How a group call sounds still has to be tried by hand.

| Goal | Today | Still needed |
| --- | --- | --- |
| 1. Single server | One static binary with one settings file, installed by hand, behind Apache with certbot. Mail goes through Resend | Debian package, apt repository, automatic TLS certificate |
| 2. One client | Web app, plus a Wails v2 desktop app that loads the hosted site and builds for Windows, macOS and Linux | A release of the desktop app that goes with the messenger, after trying it on Windows and macOS. Then iOS and Android, and a choice of server in the app instead of a fixed address |
| 3. Port 443 | Signalling, call audio, messages and files over WebSocket on TCP 443 | A test from a network that allows nothing else |
| 4. Standards | Our own documented protocol between client and server. SIP, SDP and RTP for an outside line, which is a SIP account that somebody brings for their own account. Web Push for notifications | A test of the outside line with real providers |
| 5. Privacy | State file that only the server can read, without groups in it, deleting an account removes everything in it, and no third-party assets. Resend sees the email addresses and codes | Retention rules for accounts that nobody uses, encrypted backups, end-to-end encryption of calls and messages |
| 6. Onboarding | A username for a confirmed email address, several devices on one account, changing the username and the address, and adding people by username | Trying it on people who have never heard of SIP |
| 7. Abuse | No account without a confirmed address, limits on codes and new accounts per address and per network, and on calls and messages per account. At most eight people in a group. Outside calls only go over a line somebody brought, at their own cost, and the client says to set a spending limit at the provider | A limit on how much can be sent in files |
| 8. Audio | Wideband Opus from end to end at 16 kbit/s, without transcoding. Late audio is dropped, and the client shows the delay. G.711 on outside lines. Group calls for up to eight, mixed by each client | A listening test, also with several people on speakers, and measuring the delay over an hour, also with eight people and on older phones |
| 9. Files | Streamed through the server on a connection of their own, encrypted end to end, accepted before anything is sent, and limited to 1 Mbit/s for each file unless set otherwise. Not in groups | A test with a file larger than memory, because the browser holds what it received until it is complete, and measuring what files do to a call |
| 10. Ephemeral messages | Chats and calls in the memory of the client only, removed when the chat is closed. Groups work the same way, and the server does not know them. It does not store or log messages, and the client says so during onboarding | Checking on every platform that nothing is left behind, system notifications included |

Mobile is the largest risk. Wails v2 has no mobile support, and in v3 it is
marked experimental. Before committing to it, we should build a small app that
does the two things a phone must do: ring while in the background, and keep a
call's audio running with the screen locked. If that fails, the same web assets
can go in a thin native shell, which keeps goal 2 intact apart from the use of
Wails.

## Not goals

- Scaling one installation across several servers.
- Storing messages on the server, or keeping messages or call history in a
  client after the chat is closed. That rules out any history, search, backup
  and sync between devices. Saving an open chat as a text file is up to its user.
- Storing files on the server for later delivery.
- Calls or messages between users of different installations, for now. Numbers
  begin with the server they are on, and the settings have a list of servers, so
  that it can be added. [FEDERATION.md](FEDERATION.md) has what is in the way.
- Transcoding audio on the server.
- Direct connections between clients, for now.
- Groups of more than eight people, and public channels that people can find and join.
- Files in groups, and outside lines in group calls, for now.
- Video and screen sharing. Websip is for chat and telephony.
- A telephone line of the server's own, for all its users. People bring their own.
- Emergency calls. The client must say that it cannot make them.
