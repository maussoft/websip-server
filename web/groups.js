// Chats and calls with more than two people, on top of what the model knows of
// those between two. The server keeps no groups: each message and call comes with
// the list of who is in it. See GROUPS.md.
//
// A group is a chat like any other, under a key that is not a number. What it has
// besides is in chat(), and its call in running, whether or not we are in it.

import { Model, TYPING_LASTS, randomHex, underWay } from './model.js';
import { MOST, newKeys, sign, genuine, cleanName } from './lists.js';

const GROUP = 'group:';
export const isGroup = (key) => typeof key === 'string' && key.startsWith(GROUP);
const keyOf = (id) => GROUP + id;

// and puts names in a sentence.
export const and = (names) => (names.length < 2 ? names.join('') : names.slice(0, -1).join(', ') + ' and ' + names.at(-1));

export class GroupModel extends Model {
  constructor(options) {
    super(options);
    this.work = Promise.resolve(); // what is being done with groups, in the order it came
    this.parted = new Map(); // the version of the list of each group that was left
    this.rejoin = null; // the call this device was in before the page was reloaded
  }

  // ------------------------------------------------------------- people --

  chat(key) {
    const chat = super.chat(key);
    if (isGroup(key) && !chat.left) {
      Object.assign(chat, {
        group: null, // the newest list
        keys: null, // only on the device that started it
        left: new Set(), // who closed the chat since that list
        gone: new Set(), // who has no account any more
        out: false, // whether we were removed
        told: false, // whether anybody else has heard of it
        sure: false, // whether the owner has said so themselves
        list: null, // the last change of ours, until everybody has it
        typists: new Map(),
        running: null,
        order: [], // in which people were first seen, for their colours
      });
    }
    return chat;
  }

  groups() { return [...this.chats.values()].filter((c) => c.group); }

  // members is who is still there, and others is who of them is not us.
  members(key) {
    const { group, left, gone } = this.chats.get(key);
    return group.members.filter((n) => !left.has(n) && !gone.has(n));
  }

  others(key) { return this.members(key).filter((n) => n !== this.account.number); }

  // mine is whether this device can change who is in the group.
  mine(key) {
    const chat = this.chats.get(key);
    return !!chat && !!chat.keys;
  }

  // people is what a group without a name is called.
  people(key) {
    const names = this.others(key).map((n) => this.short(n));
    if (!names.length) return 'Only you';
    return names.length < 4 ? and(names) : names[0] + ', ' + names[1] + ' and ' + (names.length - 2) + ' others';
  }

  name(key) {
    if (!isGroup(key)) return super.name(key);
    const chat = this.chats.get(key);
    return chat ? chat.group.name || this.people(key) : 'Group';
  }

  label(key) {
    if (!isGroup(key)) return super.label(key);
    const n = this.chats.has(key) ? this.members(key).length : 0;
    return n === 1 ? '1 person' : n + ' people';
  }

  short(key) { return isGroup(key) ? this.name(key) : super.short(key); }

  // who is what to call somebody in a sentence, with ourselves.
  who(number) { return number === this.account.number ? 'You' : this.short(number); }

  refresh(key) { if (!isGroup(key)) super.refresh(key); }

  // ------------------------------------------------------------ the list --

  // start makes a group and returns its key. Nobody hears of it before the first
  // message or call.
  async start(numbers, name) {
    const keys = await newKeys();
    const me = this.account.number;
    const group = await sign(keys, { version: 1, owner: me, members: [me, ...numbers], name: cleanName(name) });
    const chat = this.blank(group);
    chat.keys = keys;
    chat.sure = true;
    this.on.changed();
    return chat.number;
  }

  blank(group) {
    const chat = this.chat(keyOf(group.id));
    chat.group = group;
    return chat;
  }

  // change gives a group of ours other people or another name.
  change(key, { others, name }) {
    return this.inTurn(async () => {
      const chat = this.chats.get(key);
      if (!chat || !chat.keys) return;
      const me = this.account.number;
      const was = this.others(key);
      const members = [me, ...(others || was)];
      const next = name === undefined ? chat.group.name || '' : cleanName(name);
      if (members.length > MOST) throw new Error('A group can have ' + MOST + ' people.');
      if (next === (chat.group.name || '') && members.length === was.length + 1 && was.every((n) => members.includes(n))) return;
      const group = await sign(chat.keys, { version: chat.group.version + 1, owner: me, members, name: next });
      if (this.chats.get(key) !== chat) return; // closed in the meantime
      // Also to those who are not on it any more, or they would not know.
      const to = new Set([...was, ...members, ...(chat.list ? this.lacking(chat, chat.list) : [])]);
      to.delete(me);
      this.adopt(chat, group);
      if (chat.told) {
        chat.list = { kind: 'list', mine: true, msg: randomHex(8), state: 'sending', to: [...to], got: new Set(), slow: new Set() };
        this.transmit(key, chat.list);
      }
    });
  }

  // adopt puts a newer list in place, and says in the chat what is different.
  adopt(chat, group) {
    const me = this.account.number;
    const was = this.members(chat.number);
    const before = chat.group;
    const owner = this.who(group.owner);
    chat.group = group;
    for (const n of group.members) chat.left.delete(n);
    if ((before.name || '') !== (group.name || '')) {
      this.note(chat, group.name ? owner + ' named the group “' + group.name + '”' : owner + ' removed the name of the group');
    }
    const called = (numbers) => and(numbers.map((n) => (n === me ? 'you' : this.short(n))));
    const added = group.members.filter((n) => !was.includes(n) && !chat.gone.has(n));
    const removed = was.filter((n) => !group.members.includes(n));
    if (added.length) this.note(chat, owner + ' added ' + called(added));
    if (removed.length) this.note(chat, owner + ' removed ' + called(removed));
    chat.out = !group.members.includes(me);
    if (chat.out) chat.running = null;
    this.settle(chat);
  }

  note(chat, text) { this.add(chat.number, { kind: 'note', text }); }

  // take looks at the list that something came with, and returns the chat it is
  // for, if we are to have one.
  async take(m) {
    const g = m.group;
    const key = keyOf(g.id);
    const there = this.chats.get(key);
    if (!(there && there.group.sig === g.sig) && !(await genuine(g))) return null;
    if (!this.account) return null; // logged out while that took its time
    const me = this.account.number;
    if (Array.isArray(m.usernames)) g.members.forEach((n, i) => this.called(n, m.usernames[i]));
    let chat = this.chats.get(key);
    if (!chat) {
      if (!g.members.includes(me) || this.blocked.has(g.owner)) return null;
      if (this.parted.get(g.id) >= g.version) {
        // They have not heard that we left.
        if (m.from !== me) this.net.tell({ type: 'group-leave', numbers: [m.from], group: { id: g.id } });
        return null;
      }
      this.parted.delete(g.id);
      chat = this.blank(g);
      chat.told = true;
    } else if (g.version > chat.group.version && g.owner === chat.group.owner) this.adopt(chat, g);
    if (m.from === g.owner) chat.sure = true;
    return chat;
  }

  // ------------------------------------------------------------ sending --

  send(key, text) {
    if (isGroup(key) && text.trim()) {
      if (this.chats.get(key).out) return 'You are not in this group any more.';
      if (!this.others(key).length) return 'There is nobody else in this group.';
    }
    return super.send(key, text);
  }

  // lacking is who does not have something of ours yet. A new list is also for
  // those who are not on it.
  lacking(chat, item) {
    return item.to.filter((n) => !item.got.has(n) && !chat.gone.has(n) &&
      (item.kind === 'list' || chat.group.members.includes(n) && !chat.left.has(n)) &&
      (item.kind !== 'file' || item.people.get(n).stage === 'offered'));
  }

  // settle sees what is still waiting, after somebody has it or is not there any
  // more.
  settle(chat) {
    for (const item of [...chat.items, chat.list]) {
      if (!item || !item.to || item.state === 'failed') continue;
      if (item.kind === 'file' && item.stage === 'offered') {
        const there = chat.out ? [] : this.others(chat.number);
        for (const [n, part] of item.people) if (!there.includes(n)) super.cancelFile(n, part);
      }
      const rest = this.lacking(chat, item);
      if (!rest.length) item.state = 'delivered';
      else if (item.state !== 'sending') item.state = rest.some((n) => item.slow.has(n)) ? 'waiting' : 'sent';
    }
    if (chat.list && chat.list.state === 'delivered') chat.list = null;
  }

  // waitingFor is who to name under a message.
  waitingFor(key, item) {
    return this.lacking(this.chats.get(key), item).filter((n) => item.slow.has(n));
  }

  transmit(key, item, only) {
    if (!isGroup(key)) {
      super.transmit(key, item);
      return;
    }
    const chat = this.chats.get(key);
    if (!item.to) Object.assign(item, { to: this.others(key), got: new Set(), slow: new Set() });
    chat.told = true;
    if (!this.loggedIn) return; // goes along after logging in
    const numbers = only ? [only] : this.lacking(chat, item);
    if (!numbers.length) return;
    this.net.ask({
      numbers, group: chat.group,
      ...(item.kind === 'file' ? this.offerOf(item) :
        { type: item.kind === 'list' ? 'group-list' : 'message', msg: item.msg, ...(item.kind === 'text' && { text: item.text }) }),
    }).then((a) => {
      if (item.state === 'sending') item.state = 'sent';
      for (const n of a.gone || []) {
        if (chat.gone.has(n) || chat.left.has(n)) continue;
        if (chat.group.members.includes(n)) this.note(chat, this.short(n) + ' has no account any more');
        chat.gone.add(n);
      }
      this.settle(chat);
      this.on.changed();
    }, (e) => this.refused(key, item, e));
  }

  // flush is for one person, who may be in any group, or for everybody in one.
  flush(key) {
    if (isGroup(key)) {
      const chat = this.chats.get(key);
      if (!chat) return;
      if (chat.list) this.transmit(key, chat.list);
      for (const item of this.undelivered(key)) this.transmit(key, item);
      return;
    }
    super.flush(key);
    for (const chat of this.groups()) {
      for (const item of this.owed(chat, key)) {
        item.slow.delete(key);
        this.transmit(chat.number, item, key);
      }
    }
  }

  // owed is what somebody does not have yet of a group.
  owed(chat, number) {
    return [chat.list, ...this.undelivered(chat.number)].filter((i) => i && i.to && this.lacking(chat, i).includes(number));
  }

  // forget lets the server do so, unless something else waits for the same person.
  forget(number) {
    if (this.undelivered(number).length || this.groups().some((c) => this.owed(c, number).length)) return;
    super.forget(number);
  }

  // -------------------------------------------------------------- files --
  //
  // A file goes to each person apart. Here it is one item, which is on offer until
  // it is over for everybody, and people has the transfer to each of them. The
  // server has them take turns.

  async sendFile(key, blob) {
    if (!isGroup(key)) {
      await super.sendFile(key, blob);
      return;
    }
    const keys = await this.courier.newKeys();
    const chat = this.chats.get(key);
    const to = chat && !chat.out ? this.others(key) : [];
    if (!to.length) return;
    const item = {
      kind: 'file', mine: true, msg: randomHex(8), name: blob.name, size: blob.size, keys, state: 'sending', stage: 'offered',
      to, got: new Set(), slow: new Set(), people: new Map(),
    };
    for (const number of to) {
      item.people.set(number, { whole: item, number, mine: true, msg: item.msg, name: item.name, size: item.size, blob, keys, stage: 'offered', got: 0 });
    }
    this.add(key, item);
    this.transmit(key, item);
    this.on.changed();
  }

  offerOf(f) { return { type: 'file-offer', file: f.msg, name: f.name, size: f.size, pub: f.keys.pub }; }

  offerAgain(key) {
    if (!isGroup(key)) {
      super.offerAgain(key);
      return;
    }
    const chat = this.chats.get(key);
    for (const f of this.files(key)) {
      if (!f.people || f.stage !== 'offered') continue;
      const numbers = this.others(key).filter((n) => f.got.has(n) && f.people.get(n).stage === 'offered');
      if (numbers.length) this.net.ask({ ...this.offerOf(f), numbers, group: chat.group, known: true }).catch(() => {});
    }
  }

  // requeue ends what the server has given up on while we were away.
  requeue(queued) {
    const me = this.account.number;
    for (const chat of this.groups()) {
      for (const f of this.files(chat.number).flatMap((x) => (x.people ? [...x.people.values()] : [x]))) {
        const from = f.mine ? me : f.from, to = f.mine ? f.number : me;
        if (f.stage === 'queued' && !queued.some((q) => q.from === from && q.to === to && q.file === f.msg)) this.endFile(f, 'failed');
      }
    }
  }

  filesWith(number) {
    return [...super.filesWith(number), ...this.groups().flatMap((chat) => this.files(chat.number))
      .map((f) => (f.people ? f.people.get(number) : f.from === number && f)).filter(Boolean)];
  }

  endFile(f, stage) {
    if (f.people) for (const part of f.people.values()) super.endFile(part, stage);
    else super.endFile(f, stage);
  }

  fileOver({ whole }) {
    if (!whole || whole.stage !== 'offered') return;
    const parts = [...whole.people.values()];
    if (parts.some(underWay)) return;
    whole.stage = ['done', 'failed', 'cancelled'].find((stage) => parts.some((p) => p.stage === stage)) || 'cancelled';
    whole.keys = null;
  }

  cancelFile(key, f) {
    if (!f.people) {
      super.cancelFile(key, f);
      return;
    }
    for (const [n, part] of f.people) {
      if (underWay(part)) part.stopped = true; // by us, and not turned down
      super.cancelFile(n, part);
    }
  }

  async offeredHere(m) {
    if (!this.first(m.from, m.file)) return;
    const chat = await this.take(m);
    if (!chat || this.blocked.has(m.from) || !chat.group.members.includes(m.from) || chat.out) {
      this.net.tell({ type: 'file-cancel', to: m.from, file: m.file });
      return;
    }
    chat.left.delete(m.from);
    this.add(chat.number, {
      kind: 'file', mine: false, from: m.from, msg: m.file, name: m.name, size: m.size, theirs: m.pub, stage: 'offered', got: 0,
    });
    chat.typists.delete(m.from);
    this.attention(chat, 'message', m.from);
  }

  // ------------------------------------------------------------- typing --

  tellTyping(key) {
    if (!isGroup(key)) super.tellTyping(key);
    else if (!this.chats.get(key).out) this.net.tell({ type: 'typing', numbers: this.others(key), group: { id: key.slice(GROUP.length) } });
  }

  // typing people is who is typing in a group now.
  typists(key) {
    const now = this.now();
    return [...this.chats.get(key).typists].filter(([, until]) => until > now).map(([n]) => n);
  }

  isTyping(key) { return isGroup(key) ? this.chats.has(key) && this.typists(key).length > 0 : super.isTyping(key); }

  lost() {
    for (const chat of this.groups()) chat.typists.clear();
    super.lost();
  }

  // close leaves the group, and the others are told.
  close(key) {
    const chat = this.chats.get(key);
    if (!isGroup(key) || !chat) {
      super.close(key);
      return;
    }
    if (this.call && this.call.number === key) this.hangUp();
    if (chat.told && !chat.out) {
      this.net.tell({ type: 'group-leave', numbers: this.others(key), group: { id: chat.group.id } });
    }
    this.shut(chat);
    this.on.changed();
  }

  // shut removes a group from this device.
  shut(chat) {
    const waiting = new Set([chat.list, ...this.undelivered(chat.number)].flatMap((i) => (i && i.to ? this.lacking(chat, i) : [])));
    for (const f of this.files(chat.number)) this.cancelFile(chat.number, f);
    this.parted.set(chat.group.id, chat.group.version);
    clearTimeout(this.retrying.get(chat.number));
    this.retrying.delete(chat.number);
    this.lastTyping.delete(chat.number);
    chat.items.length = 0;
    this.chats.delete(chat.number);
    for (const n of waiting) this.forget(n);
  }

  wipe() {
    super.wipe();
    this.parted.clear();
  }

  // ----------------------------------------------------- from the server --

  // inTurn does something after all that came before it. A signature takes a
  // moment to check, and what comes next must not overtake it.
  inTurn(f) {
    const done = this.work.then(f);
    this.work = done.catch(() => {});
    return done.finally(() => this.on.changed());
  }

  message(m) {
    if (m.group) {
      this.inTurn(() => this.account && this.groupMessage(m)).catch((e) => console.error('group:', e));
      return;
    }
    if (m.type === 'waiting' || m.type === 'received') {
      const number = m.to || m.from;
      for (const chat of this.groups()) {
        const item = [chat.list, ...chat.items].find((i) => i && i.to && i.msg === m.msg);
        if (!item || !item.to.includes(number)) continue;
        (m.type === 'waiting' ? item.slow : item.got).add(number);
        this.settle(chat);
      }
    }
    if (m.type === 'mute' && m.number) {
      for (const { running } of this.groups()) {
        const somebody = running && running.id === m.call && running.people.find((p) => p.number === m.number);
        if (somebody) somebody.muted = !!m.muted;
      }
    }
    super.message(m);
  }

  async groupMessage(m) {
    const me = this.account.number;
    if (m.from) this.called(m.from, m.username);
    const chat = this.chats.get(keyOf(m.group.id));
    const inIt = !!chat && this.members(chat.number).includes(m.from);
    switch (m.type) {
      case 'typing':
        if (!inIt) return;
        chat.typists.set(m.from, this.now() + TYPING_LASTS);
        setTimeout(() => this.on.changed(), TYPING_LASTS + 50);
        break;
      case 'group-leave':
        if (m.from === me) { // on another device
          if (!chat) return;
          if (this.call && this.call.number === chat.number) this.endCall('elsewhere', true);
          this.shut(chat);
        } else if (inIt) this.leaves(chat, m.from);
        break;
      case 'group-list':
        if (m.from === me || this.first(m.from, m.msg)) await this.take(m);
        break;
      case 'message': await this.says(m); break;
      case 'file-offer': await this.offeredHere(m); break;
      case 'group-call': await this.callChanged(m); break;
    }
  }

  leaves(chat, number) {
    chat.left.add(number);
    chat.typists.delete(number);
    this.note(chat, this.short(number) + ' left' + (number === chat.group.owner ? '. Who is in the group cannot be changed any more' : ''));
    this.settle(chat);
  }

  async says(m) {
    const own = m.from === this.account.number; // from another device
    if (!(own ? this.fresh('> ' + m.group.id + ' ' + m.msg) : this.first(m.from, m.msg))) return;
    const chat = await this.take(m);
    if (!chat || this.blocked.has(m.from) || !chat.group.members.includes(m.from) || chat.out) return;
    chat.left.delete(m.from); // it was opened there again
    if (own) {
      this.add(chat.number, { kind: 'text', mine: true, copy: true, text: m.text, msg: m.msg, state: 'sent' });
      chat.unread = 0; // whoever answers has read it
      return;
    }
    this.add(chat.number, { kind: 'text', mine: false, from: m.from, text: m.text });
    chat.typists.delete(m.from);
    this.attention(chat, 'message', m.from);
  }

  // colour is a small number for somebody, that stays theirs.
  colour(key, number) {
    const { order } = this.chats.get(key);
    if (!order.includes(number)) order.push(number);
    return order.indexOf(number);
  }

  // ---------------------------------------------------------------- saving --

  titleOf(key) {
    if (!isGroup(key)) return super.titleOf(key);
    const all = this.members(key).map((n) => {
      const label = n === this.account.number ? this.account.username : this.label(n);
      return n === this.account.number || this.name(n) === label ? label : this.name(n) + ' (' + label + ')';
    });
    const { name } = this.chats.get(key).group;
    return ['Group chat of ' + this.account.username + (name ? ': ' + name : ''), 'With ' + all.join(', ')];
  }

  fileNameOf(key) {
    return isGroup(key) ? 'group ' + this.name(key).replace(/[\\/:*?"<>|]/g, '-') : super.fileNameOf(key);
  }

  sayer(key, item) { return isGroup(key) ? this.name(item.from) : super.sayer(key, item); }

  // --------------------------------------------------------------- calls --

  entered(a) {
    // The server says it again for each that is still there.
    for (const chat of this.groups()) chat.running = null;
    super.entered(a);
  }

  // callChanged is how a call in a group is now: who is in it, and for whom it rings.
  async callChanged(m) {
    const me = this.account.number;
    const ours = () => (this.call && this.call.id === m.call ? this.call : null);
    if (m.over) {
      const chat = this.chats.get(keyOf(m.group.id));
      if (ours()) this.endCall(m.reason);
      else if (chat && chat.running && chat.running.id === m.call && !chat.running.noted) {
        this.add(chat.number, { kind: 'call', label: 'Group call', lasted: chat.running.since ? this.lasting(chat.running.since) : '', missed: false });
      }
      if (chat) chat.running = null;
      if (this.rejoin === m.call) this.rejoin = null;
      return;
    }
    const chat = await this.take(m);
    if (!chat || chat.out) return;
    const key = chat.number;
    const was = chat.running;
    const inside = m.people.some((p) => p.number === me);
    const rings = m.ringing.includes(me);
    chat.running = {
      id: m.call, from: m.from, people: m.people, ringing: m.ringing,
      since: m.seconds === undefined ? 0 : this.now() - m.seconds * 1000,
      noted: !!was && was.id === m.call && was.noted, // whether the chat has something about it
    };
    let call = ours();
    if (call && call.state === 'incoming' && !(inside && call.joining)) {
      call.unsure = false;
      if (!rings) this.endCall(inside ? 'elsewhere' : m.ringing.length ? 'declined' : 'no-answer');
      return;
    }
    if (!call && rings && !this.call) {
      if (this.over === m.call) { // declined while there was no connection
        this.net.ask({ type: 'decline', call: m.call }).catch(() => {});
        return;
      }
      this.call = { id: m.call, number: key, group: true, from: m.from, incoming: true, state: 'incoming', since: 0, muted: false };
      this.on.alert(key, 'call', m.from);
      return;
    }
    if (!call && inside && !this.call && this.rejoin === m.call) {
      call = this.call = { id: m.call, number: key, group: true, incoming: false, state: 'joining', since: chat.running.since, muted: false };
      this.tellMuted();
    }
    if (!call) return;
    if (!inside) {
      if (call.state === 'up' || call.state === 'ringing') this.endCall('failed');
      return;
    }
    this.rejoin = null;
    if (call.state !== 'up' && m.people.length > 1) {
      call.state = 'up';
      call.since = call.since || this.now();
      this.on.call('up');
    } else if (call.state === 'joining') call.state = 'ringing';
    this.on.call('people');
  }

  // voices is the slot of everybody we hear in our call.
  voices() {
    const chat = this.call && this.chats.get(this.call.number);
    return chat && chat.running ? chat.running.people.filter((p) => p.number !== this.account.number) : [];
  }

  // dial starts a call in a group, or joins the one that is there.
  dial(key) {
    if (!isGroup(key)) return super.dial(key);
    const chat = this.chats.get(key);
    const call = { id: null, number: key, group: true, incoming: false, state: 'dialing', since: 0, muted: false };
    this.call = call;
    chat.told = true;
    this.on.changed();
    if (chat.running) {
      call.id = chat.running.id;
      return this.join(call);
    }
    return this.net.ask({ type: 'call', numbers: this.others(key), group: chat.group }).then((a) => {
      if (this.call !== call) { // given up on before it had begun
        this.net.ask({ type: 'hangup', call: a.call }).catch(() => {});
        return;
      }
      call.id = a.call;
      if (call.state === 'dialing') call.state = 'ringing';
      this.on.changed();
    }, (e) => {
      if (this.call === call) this.drop();
      throw e;
    });
  }

  join(call) {
    if (this.over === call.id) this.over = null;
    return this.net.ask({ type: 'join', call: call.id }).then(() => {
      if (this.call !== call) this.net.ask({ type: 'hangup', call: call.id }).catch(() => {});
    }, (e) => {
      if (this.call === call && call.state !== 'incoming') this.drop();
      call.joining = false;
      throw e;
    });
  }

  answer() {
    const call = this.call;
    if (!call || !call.group) return super.answer();
    if (call.state !== 'incoming' || call.joining) return Promise.resolve();
    call.joining = true;
    return this.join(call);
  }

  reconcileCall(there) {
    if (!there || !there.group) {
      super.reconcileCall(there);
      return;
    }
    if (there.call === this.over) { // ended while there was no connection
      this.net.ask({ type: 'hangup', call: there.call }).catch(() => {});
      super.reconcileCall(null);
      return;
    }
    if (this.call && this.call.id === there.call) {
      this.tellMuted();
      return;
    }
    if (this.call) this.endCall('failed');
    this.rejoin = there.call; // all about it comes right after this
  }

  endCall(reason, here = false, detail = '') {
    const call = this.call;
    const chat = call && call.group && this.chats.get(call.number);
    if (chat && chat.running) chat.running.noted = true;
    super.endCall(reason, here, detail);
  }
}
