# Federation

People on one websip server cannot reach people on another. This is a list of
what has to be solved before they can. Nothing in it is decided, and nothing of
it is built, apart from what the first section says.

## What is there now

- Every number begins with three digits for the server it is on, set with
  `-server-id`. A number therefore says where to go.
- `-server-list` names the servers to work with, as `id=host`. It is read and
  checked at the start, and not used.

A number of another server is treated like one that does not exist.

## Identity

**Who gives out the server ids?** Three digits leave room for 900 servers, and
nothing stops two of them from picking the same. The default is 100, so every
server that never thought about it has that one. Within a closed group the
administrators can agree on a list. An open network needs a registry, which is a
party that everybody depends on, or names that are unique by themselves, such as
domains.

**A server cannot change its id.** It is in all its numbers, and those are in the
contacts of people on other servers. Two servers that both began with 100 and
want to federate need a way to renumber one of them, with the old numbers
forwarded or the contacts corrected.

**A server that is gone.** Its id can be given to another one. Old contacts then
point at strangers. Ids should not be used twice, or a contact has to remember
more than the number, such as a key.

**Six digits are few.** They are enough for one server, but easy to try one by
one. The number of a deleted account can also be given out again, and somebody on
another server who still has it as a contact reaches the wrong person. Within one
server this exists too, but there the server could keep track of it.

**Moving to another server** means another number, so everybody has to add you
again.

## Usernames and the telephone book

**Usernames are unique per server only.** There can be a `mara` on every one. A
client has to show which is meant, and people have to be able to type it. That
asks for something like `mara@chat.example.org`, which looks like an email
address and is none. Within the own server the short form can stay.

**Who is called what?** The other server says which username goes with a number,
and it can say anything, such as a name that looks like somebody else's. The
client has to show the server with every name that comes from outside.

**Lookups across servers.** `lookup` gives a clear answer about who exists, which
is limited per account. Another server can ask on behalf of any number of made up
accounts, so there has to be a limit per server as well. Whoever is looked up, and
by whom, becomes known to both servers.

**A changed username** is told to contacts that are online. Between servers that
message can get lost, so names have to be refreshed now and then.

## Trust between servers

**Proving who is who.** A server has to know that the other end really is 101
before it believes anything about 101. TLS proves the host of the server that is
connected to, but not of the one that connects. Options are a client certificate,
a shared secret per pair, or signed requests with a key from the list.

**What one server may say.** It can speak for its own numbers only. Every `from`
has to be checked against the id of the connection it came over.

**The list has to match on both sides.** If 100 lists 101 and not the other way
around, calls work in one direction or fail without a reason that anybody
understands. The same goes for an id that points at different hosts on two
servers.

**A server that turns bad**, or is broken into, can send as any of its accounts.
There has to be a way to cut one off, and the users on both sides should be able
to see that this is why somebody cannot be reached.

## Privacy

**More servers see more.** Who talks to whom, when, and from which server becomes
known to two administrators instead of one. Calls and messages are not encrypted
end to end, so the other server can read and hear them too. Within one server
people know whom they trust. Here they do not choose the server of the other
person. End-to-end encryption should probably come first.

**Keys pass through the servers.** Files are encrypted end to end, but the public
keys come from the server. With two servers in between there are two that could
put themselves in the middle. This needs a way to compare keys.

**Ephemeral messages become a promise of somebody else.** We do not store or log
messages. We cannot see whether the other server keeps to that, so the client must
not say it for them.

**Presence** is shown only to people who have each other as a contact. The server
compares both lists in memory. With two servers each has one of the lists, so one
of them has to tell the other who is interested, also when it is not mutual.

**Blocking is silent.** To somebody who is blocked the other looks offline. If the
server of the blocked person is to handle that, it has to be told, and it could
tell its user. So it has to be done by the server of the person who blocks, and
its answers and their timing may not give it away.

**Deleting an account** removes everything the server has about it. Whatever other
servers have seen is beyond that.

## Abuse

**The door is as good as the worst door.** We require a confirmed email address,
and limit what each account can do. Another server may do neither. Limits per
account mean nothing if somebody can make up accounts by the thousand, so there
have to be limits per server, and these also hit the honest people there.

**Reporting.** There is nobody to complain to about a user of another server, other
than its administrator. Blocking a whole server, by a user or by an administrator,
does not exist yet.

**The server as a weapon.** A server that connects to addresses from a list is
fine. One that connects to whatever host is in an address somebody typed can be
made to reach into its own network, or to flood others. The checks of the outside
line have to apply here too.

## Calls, messages and files

**Calls.** Audio passes through two servers instead of one, over two or three TCP
connections. Each can hold up the audio behind a lost packet, so delay and stutter
add up. Frame size and bitrate are set per server and need to be agreed.

**One device per call, across servers.** A call rings on all devices of somebody
and goes to the one that answers. Which one that is, is decided by the server of
the person who is called. If two messages cross, such as an answer and a hangup,
both servers have to come to the same end. Today that takes one lock in one
process.

**A link that drops.** Now a call waits 20 seconds for a client that lost its
connection. With a link between servers all calls over it are lost at once, and
each side has to clean up by itself.

**Waiting messages.** A message for somebody who is offline waits at the sender,
whose server remembers that there is one and says `ready` later. Between servers
that has to survive a restart of either one, or be asked for again. If it goes
wrong a message waits for ever without an error.

**Delivered exactly once on the screen.** Clients already handle a message that
comes twice. They recognise it by sender and id, which keeps working as long as
the number of the sender does not change on the way.

**Files.** A file goes to the one device that accepts it. It would pass through
both servers, which doubles the traffic, or the receiver connects to the server of
the sender directly, which shows that server their IP address. The largest size
and the speed differ per server, and the lowest has to win and be shown before
sending.

**Outside lines** belong to one account and should stay that way. A call from
another server must never be able to go out over somebody's SIP account here.

## Running it

**Versions.** Client and server are always upgraded together, so there is one
version of the protocol and no support for older ones. Servers of different
administrators are not. The protocol between servers needs versions and a way to
agree on one.

**Who connects to whom.** One connection per pair, opened by whoever needs it
first, or one in each direction? With a list that everybody has, the number of
connections grows with the square of the number of servers.

**Changing the list** takes a restart of the server now, which ends all calls.

**When it does not work**, people have to see that the other server cannot be
reached, and not that somebody is offline. Administrators need to see the state of
each link, without seeing who uses it.

**Testing** needs at least two servers in one test, with a link that can be slow,
drop, and deliver things out of order.

## A possible order

1. Agree on identity: ids, addresses with a server in them, and a key per server.
2. A link between two servers on each other's list, with versions and limits.
3. Lookup, contacts and presence.
4. Messages, with waiting and delivery.
5. Calls, after measuring the delay over two servers.
6. Files.

End-to-end encryption of messages and calls belongs before step 4, because adding
it later means that everybody has to upgrade at the same time.
