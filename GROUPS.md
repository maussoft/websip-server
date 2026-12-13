# Group chat and group calls

This is how a chat and a call with more than two people work, and why. Both are
built. The exact messages are in [PROTOCOL.md](PROTOCOL.md#groups), and what was
decided on the way is at the end.

## In short

- A group is a chat with more people in it, and is as ephemeral as any other. It
  exists on the devices that have it open, and the server does not know it.
- A group has at most 8 people. Whoever starts it is the owner, and only the owner
  can add and remove people and give the group a name.
- A message goes to the server once, which passes it on to each member.
- A group call is opened from a group chat. The server passes the audio of
  everybody on to everybody else, and does not mix or transcode it. Each client
  does the mixing itself.
- A file goes to each person who accepts it apart, one after the other.
- Outside lines stay between two.

## What a group is

### Why the server does not keep it

The obvious way is a table of groups on the server, with a name, members and an
owner. That would be the first thing the server stores about who talks to whom,
and it would outlive the conversation. It goes against goals 5 and 10.

So a group exists only on the devices of its members. Every message carries the
list of who is in it, so a device that has never heard of the group can open the
chat from any message. Nobody has to accept an invitation first, as nobody has to
for a chat between two.

### The owner and the list

Whoever starts a group is its owner, and is the only one who can add and remove
people. With one person who changes the list, two changes can never conflict, and
nobody has to keep the list for the others.

The others have to be able to tell that a list comes from the owner, also when
they get it from somebody else. So the device of the owner makes a key pair for
the group (ECDSA P-256, which every browser has) and signs each list:

    {"id": "g7Qx...", "pub": "...", "version": 3, "owner": "100482913",
     "name": "Friday layout", "members": ["100482913", "100100456", "100100789"], "sig": "..."}

`id` is the SHA-256 of `pub`, so nobody can sign for a group with another key.
`sig` covers everything else in it. A client:

- ignores a list with a wrong signature, with more than 8 members, with a name of
  more than 40 characters, or with another owner than before
- keeps the one with the highest `version`, whoever it came from
- sends the list it has with every message, so that somebody who missed a change
  hears of it from the first one who writes
- ignores a message from somebody who is not on the newest list it has, and does
  not send to them any more

**Adding** somebody gives them the group from then on. They see nothing of what
was said before. The others see that they were added, and by whom.

**Removing** somebody is done by the clients of the others, when they have the new
list. Somebody who was offline can still send to the person who was removed, until
the new list reaches them. The owner sends it to that person too, and their client
says that they were removed and cannot write there any more. What they have seen
stays on their device until they close the chat.

**When the owner is gone** the list stays as it is. The group goes on, people can
still leave, nobody can be added or removed, and the name stays. That happens when the owner
closes the group, and also when they reload the page or quit the app, as the key
is only in the memory of the device that started the group, like the chat itself.
For another list somebody starts a new group, which the client can fill in with
the people of this one. The client tells the owner this before closing.

There is one owner, on one device. Handing the group over, or a second owner,
brings back the conflicts that a single owner avoids.

### Opening and closing

The rules of goal 10 stay, with one addition:

- The chat opens with the first message or call, and is removed from a device
  when it is closed there.
- **Closing a group leaves it.** The others are told, and stop sending to you. In
  a chat between two nobody is told, and there a new message opens the chat again.
  In a group that would happen with every message between the others, and there
  would be no way out.

Leaving is sent to those who are online and is not kept for the rest, since the
device that left has forgotten the group. Somebody who was offline may therefore
write to you once more, which opens the group again. Closing it again tells them.
The account leaves and not the device, so the group closes on your other devices
too. The client says so before closing.

The owner's device leaves somebody who left out of the next list. The owner can
add them again, which opens the group for them again. Whoever does not want that
can block the owner: a client does not open a group whose owner is blocked, also
not when the message comes from another member.

### The name

Without a name a group is shown as the people in it, such as `jan, dmitri and 2
others`, each with the name they have on this device. The owner can give it a
name, when starting it or later, and can take it away again. It has at most 40
characters, without line breaks or other control characters.

The name is in the signed list, so only the owner can change it, and a change is
a new `version` that travels as a `group-list`. Without a name the field is left
out. The others see in the chat who changed it and to what. The server passes the
name on and does not keep it, like the text of a message.

A name can insult or mislead: a group can be called after somebody who is not in
it. So the client never shows it alone as if it were a person. The list of
contacts has the icon of a group before it, and the chat has the people under it.
Whoever does not like the name can leave.

### Who sees what

Everybody in a group sees the usernames of all the others, also of those they do
not know. The client has to say that when a group is made. Presence stays as it
is: only people who have each other as a contact see whether the other is online.

Blocking works on people and not on groups. If you blocked somebody, what they
write in a group does not reach you, and to them you seem offline. You do see the
answers of the others, and the conversation has holes. The client can say that
somebody you blocked is in the group, and you can leave it.

## Group chat

### Sending

A message has a list of `numbers` in place of `to`, and `group` is new:

    sender    {"type": "message", "id": 8, "msg": "m1", "text": "hello",
               "numbers": ["100100456", "100100789"],
               "group": {"id": "g7Qx...", "version": 3, "members": [...], ..., "sig": "..."}}
    server    {"type": "ok", "re": 8, "gone": []}

    receiver  {"type": "message", "from": "100482913", "username": "mara", "msg": "m1", "text": "hello",
               "group": {...}, "usernames": [...]}

`numbers` is apart from `members` because a message may have to be sent again to one
of them only. `gone` has the numbers that no longer have an account, so that one
deleted account does not fail the message for the rest. `usernames` is filled in
by the server, in the order of `members`, as it does for the sender now.

The server checks the signature, that there are at most 8 members, that the name
is not too long, that the sender is one of them, and that everybody in `numbers` is. It does not remember any of it, so
it cannot tell that a list is an old one. The clients can.

The other devices of the sender get the same message, with their own number as
`from`.

### Waiting and delivered

Each member confirms with `received`, as now, and the client of the sender keeps
who has. A message shows `Delivered` when all have it, and otherwise who it is
waiting for. One person who stays away must not make it look as if nobody got it.

The server remembers per device and number that something is waiting, and not
what. That is enough: on `ready` for a number the client sends that person
everything they have not confirmed, from their own chat and from every group.

`forget` needs care. It drops all that a device has waiting for a number. If
somebody closes a group while a message in the chat with one of its members is
also waiting, sending `forget` would lose the `ready` for that one. So the client
sends it only for people for whom nothing else is waiting.

### Other messages

    {"type": "typing", "numbers": [...], "group": {"id": "g7Qx..."}}
    {"type": "group-leave", "numbers": [...], "group": {"id": "g7Qx..."}}
    {"type": "group-list", "msg": "m2", "numbers": [...], "group": {...}}

`group-list` is a new list from the owner. It travels like a message, so it is
confirmed with `received` and waits for somebody who is offline. `numbers` can have the
people who were removed, for which the server has to allow the owner to write to
somebody who is not a member. It counts towards the same limits as a message.

The other two are passed on with `from`, to whoever is there. `group-leave` goes to the
other devices of the sender as well. A client ignores all three from somebody
who is not in that group.

`typing` in a group counts once for what an account may send. It works as in a
chat between two: the client sends it at most every three seconds, and it wears
off after five. The chat shows `Ama is typing`, `Ama and Dmitri are typing` or
`3 people are typing`. A message from somebody ends it for them.

A push notification says who wrote, as for any message. One from an open page adds
that it is in a group, and neither says its name or who else is in it.

## Group calls

### Who does the mixing

| | Mixed by the server | Passed on by the server | Directly between clients |
| --- | --- | --- | --- |
| Server has to | decode, mix and encode for each person | copy frames | nothing |
| Each client receives | 1 stream | one per other person | one per other person |
| Each client sends | 1 stream | 1 stream | one per other person |
| Encryption end to end | impossible | possible later | possible |
| Fits the goals | no, it transcodes | yes | no, and it shows IP addresses |

The second one fits. It is also closest to what there is: `relay` passes a frame
to the other side without looking inside, and would pass it to several.

### Silence

A client in a group call sends only while somebody speaks into it, as it does in a
call between two (`Voice` in `web/audio.js`). It starts sending at once when the
microphone gets louder, along with the last few frames from before, so
that the first sound of a word is not cut off. It goes on for about half a second
after it goes down, or the ends of words are lost. What counts as quiet follows
the noise in the room, because a fixed level would let a fan through or cut off
somebody who speaks softly.

### What it costs

Opus at 16 kbit/s in frames of 20 ms is 40 bytes of audio, 50 times a second.
With the headers of our frame, WebSocket, TLS, TCP and IP that is roughly 120
bytes, or about 50 kbit/s for one voice.

Usually one person talks, and now and then two. With 8 people and two of them
talking, a client receives at most 100 kbit/s and the server sends about
0.7 Mbit/s. Nobody has to receive more because the group is larger. What the
server sends grows with the number of people, and not with the square of it.

When all 8 talk at once it is 350 kbit/s for each client and 2.8 Mbit/s for the
server. That does not last, but it has to fit, and it does on a mobile network and
on a small server. The limit of 8 comes from there.

### Ringing and joining

    caller  {"type": "call", "id": 4, "numbers": ["100100456", "100100789"], "group": {...}}
    server  {"type": "ok", "re": 4, "call": "c81f", "slot": 0}

    member  {"type": "join", "id": 9, "call": "c81f"}
    server  {"type": "ok", "re": 9, "call": "c81f", "slot": 2}

    all     {"type": "group-call", "call": "c81f", "from": "100482913", "username": "mara", "group": {...},
             "people": [{"number": "100482913", "slot": 0, "muted": false},
                        {"number": "100100789", "slot": 2, "muted": true}],
             "ringing": ["100100456"]}

    member  {"type": "mute", "call": "c81f", "muted": true}
    others  {"type": "mute", "call": "c81f", "number": "100100789", "muted": true}

- It rings for everybody, on all their devices, for 30 seconds. The first who
  joins makes the call `up`, and for the others it goes on ringing.
- `group-call` is the only thing that says how a call is. It goes to every member who
  may know of it, each time something about it changes, and a client rings when it
  finds itself in `ringing`. That is also what puts `Join` in the group chat of those who are not
  in it, for as long as the call lasts.
- `mute` is as in a call between two, and goes to everybody who is in the call.
  Whoever joins later finds it in `group-call`.
- `hangup` is leaving the call, and not ending it. `decline` stops the ringing for
  that account, which can still join later.
- The call ends when one person is left and it rings for nobody. If nobody joined
  it ends with `no-answer`.
- Somebody in another call does not hear it ring. They see that there is a call,
  and can join after their own. An account is still in one call at a time, on one
  device.
- If a connection is lost, only that person is gone, after the same 20 seconds.
- If two people start a call in the same group at once, the second one joins the
  first. The server looks for a running call with that group id, and only lets in
  somebody who is on the newest list it has seen for it.
- A `group-list` during a call changes that. Somebody who was added can join, and
  somebody who was removed is taken out of the call at once. Here the server does
  enforce it, because it is the one passing on the audio.

The server has to know the list for as long as the call lasts. It keeps them in
memory with the call, like the two ends of a call now, and not in the state file
or the log.

Somebody who blocked the caller does not hear it ring, and is not told of the
call. To the others it rings for them like for anybody who does not answer. If another member starts it, both can be in it and they hear each other.
Leaving out one voice for one listener would make a conversation that nobody can
follow. The client shows who is in the call before joining.

### Audio

A frame now says what is in it and not who it is from, because there is only one
other person. In a group call the server puts that in front, with a new type:

    client to server    as now: type 1, sequence number, payload

    server to client    byte  0     6, a voice in a group call
                        byte  1     the slot of whoever is talking
                        bytes 2-5   sequence number, big endian
                        bytes 6..   the payload

The server fills in the slot, so nobody can speak as somebody else. A slot is
given out when somebody joins, and is not used again during that call before all
others are free, so that late audio does not end up in the wrong voice.

A client that stays silent skips no sequence numbers, so silence is not taken for
loss. The first frame after a pause fills the jitter buffer again.

### In the client

`web/audio.js` is in two parts:

- `CallAudio`, the side that sends: microphone, meter, encoder
- `Far`, for each person a voice of their own: decoder, sequence numbers, jitter buffer,
  and a loudness to show who is talking

All voices go into the same audio context, which mixes them, so that the echo
canceller of the browser hears everything that comes out of the speaker. Eight
people with open speakers is still the hardest case for it.

`playback-processor.js` counts an underrun each time its queue is empty, and
silence causes that all the time, so that count cannot tell whether a connection
is poor. It fills pauses with a soft noise. In a group that would add up, so there
is one noise for the whole call and the voices have none.

The delay is shown for two people, by sending a question to the other side. In a
group there is no single other side, so the client shows only whether the
connection is poor.

### In the server

`call` in `internal/core/call.go` has a caller and a callee all through it, and
outside lines are built on that. A group call is a type of its own beside it, `room`
in `internal/core/room.go`. `Hub.joined` says which one an account is in, as
`Hub.calls` does for calls between two.

The queue of audio for a client drops the oldest frame when it is full. There is
one for each voice, or one loud person would cost the others their words. Every client has its own queue, so one with a slow connection misses
audio and holds up nobody else.

### On the screen

The call is a bar in the chat with a tag for each person in it, as in a call
between two. The tag of who is talking is green, and the one
of who is muted has a crossed out microphone. Closing the group chat leaves the call as well, and the client
says so first. Muting is the same button.

## Limits and abuse

A group lets one request reach seven people, on up to ten devices each.

- A message in a group counts once for what an account may send, because the size
  of the group limits what it can do. A member who does not exist counts
  towards unknown numbers, or groups become a way to try numbers seven at a time.
- Starting a group call counts as one call for each person it rings.
- Notifications stay limited for each sender and receiver.
- Anybody who knows your username can put you in a group with strangers, like
  anybody can write to you. Leaving stops it, and blocking the owner stops them
  from adding you again. If this turns out to be misused, a client can ask before it opens a
  group that was started by somebody who is not a contact.

## Files

A file goes to one device that accepts it, with a key made for that transfer. In
a group it is a separate transfer for each person, all sent by the sender: a file
of 100 MB for seven people is 700 MB to send. A server that copies it would need
one key for all and has to go at the pace of the slowest receiver, and whoever
accepts later would need a transfer of their own after all.

The group sees one message, and everybody accepts it or not. The transfers go one
at a time, in the order in which people accepted. The server keeps that queue,
because it knows when a transfer is over, and who is there for the next one. Each
file has its own, so two files go side by side, as they do between two people.

At the usual 1 Mbit/s, 100 MB takes 13 minutes for each person. So the client
says how much there is to send, and how long that takes, before it offers a file
for which that is more than two minutes. The largest file for a group is
`-max-group-file`, 100 MB unless said otherwise.

Somebody who leaves the group or is removed from it does not get the rest of the
file, and the next one in the queue begins.

## Encryption

Calls and messages are not encrypted end to end yet, so in a group the server can
read and hear them as well. Nothing here may make that harder to add. Messages
can be encrypted once for each member, for which `text` then becomes one text for
each number in `numbers`. Audio can have one key per call, given to everybody over
those messages. The server only needs the slot and the sequence number, and can
pass on the rest without reading it. This is another reason not to mix on the
server.

## To test

The tests of the server and the client cover the lists, the messages and how
calls begin and end. What has to be tried by hand is how it sounds: the last five of
these.

- Two members who send at the same moment, and one who was offline for both.
- Adding and removing while somebody is offline, who then writes with the old list.
- A list that was changed by somebody who is not the owner, and an old list that is
  sent again.
- A name that is changed while somebody is offline, and one that is too long or was
  changed by somebody who is not the owner.
- An owner who reloads the page, and a group that goes on without them.
- Leaving while messages wait, with a message waiting in the chat with the same
  person.
- A call in which somebody joins late, loses the connection, and comes back on
  another network.
- The delay after an hour with 8 people. It has to be what it was at the start.
- Seven decoders at once on an older phone, and on iOS in particular.
- Echo with several people on speakers.
- The first and last sounds of words, with somebody who speaks softly and in a room
  with noise.
- What one slow connection does to the others, which should be nothing.

## Decided

1. **The list is fixed once the owner is gone.** Reloading the
   page is enough for that. Keeping the key on disk would go against goal 10, and
   keeping it on the server would make the server know the group. `New group with
   these people` in the menu starts another one.
2. **A group has at most 8 people.** It could become a setting of the server, as the
   cost is for its administrator, when somebody asks.
3. **A group call rings**, like any other. For eight people it can be more of a nuisance than a
   call from one. Showing `Join` with one notification is the alternative.
4. **Messages can be in a different order for each.** Two people who write at once can see each
   other's message in a different order. The server could number them, but has no
   group to count for. It is the same in a chat between two.
