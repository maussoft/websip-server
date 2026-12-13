// Everything the messenger knows: the account, the contacts, and the open chats
// with what is in them. There is nothing about the page in here.
//
// Chats are in memory only, by design. Closing one removes it, and so does
// closing the page. Only the account and the contacts are kept.

const MAX_TEXT = 4000;
// underWay reports whether a file can still arrive.
export const underWay = (f) => f.stage === 'offered' || f.stage === 'queued' || f.stage === 'moving';

export const TYPING_LASTS = 5000;
const TYPING_EVERY = 3000;
const RETRY_AFTER = 15000;
const JOIN_WITHIN = 70000; // the server gives up on a file after a minute

// Somebody is a number in the protocol and in here, and it never changes. People
// are only ever shown the username, which can.
export const validUsername = (s) => /^[a-z][a-z0-9_-]{2,19}$/.test(s);
export const validNumber = (s) => /^[1-9]\d{8}$/.test(s);
export const typedUsername = (s) => s.replace(/\s/g, '').toLowerCase();

// Somebody on the telephone network is called tel: and their number here, so
// that the two are not to be confused.
const TEL = 'tel:';
export const isOutside = (id) => id.startsWith(TEL);
export const outsideId = (number) => TEL + number;
export const outsideNumber = (s) => s.replace(/[\s().\/-]/g, '');
export const validOutside = (s) => /^\+?[\d*#]{1,32}$/.test(s);

// links splits a text into pieces, each with an href if it is a link. Only web
// addresses are: anything else somebody sends must not run or open something.
export function links(text) {
  const pieces = [];
  let from = 0;
  for (const m of text.matchAll(/(?<![\p{L}\p{N}_@.\/-])(?:https?:\/\/|www\.)[^\s<>"]+/giu)) {
    // What ends the sentence is not part of the link, and neither is a bracket
    // that was opened before it.
    let link = m[0];
    for (;;) {
      const last = link.at(-1);
      const open = { ')': '(', ']': '[', '}': '{' }[last];
      if (open ? link.split(last).length <= link.split(open).length : !/[.,;:!?'*\u2019\u201d\u2026]/.test(last)) break;
      link = link.slice(0, -1);
    }
    const href = /^www\./i.test(link) ? 'https://' + link : link;
    if (!/^https?:\/\/[^\/?#]/i.test(href) || !URL.canParse(href) || /^www\.?$/i.test(link)) continue;
    if (m.index > from) pieces.push({ text: text.slice(from, m.index) });
    pieces.push({ text: link, href });
    from = m.index + link.length;
  }
  if (from < text.length) pieces.push({ text: text.slice(from) });
  return pieces;
}

export const clock = (ms) => {
  const s = Math.max(0, Math.floor(ms / 1000));
  return String(Math.floor(s / 60)).padStart(2, '0') + ':' + String(s % 60).padStart(2, '0');
};

export function size(n) {
  for (const unit of ['bytes', 'kB', 'MB']) {
    if (n < 1000) return (unit === 'bytes' || n >= 100 ? Math.round(n) : n.toFixed(1)) + ' ' + unit;
    n /= 1000;
  }
  return n.toFixed(1) + ' GB';
}

// stamp is a moment as it is in a saved chat, the same in every language.
const stamp = (at) => {
  const d = new Date(at), two = (n) => String(n).padStart(2, '0');
  return { day: d.getFullYear() + '-' + two(d.getMonth() + 1) + '-' + two(d.getDate()), time: two(d.getHours()) + ':' + two(d.getMinutes()) };
};

// told is an item of a chat as text.
function told(i) {
  if (i.kind === 'note') return i.text;
  if (i.kind === 'call') return i.label + (i.lasted ? ' · ' + i.lasted : '');
  if (i.kind === 'file') {
    if (i.people) return 'File: ' + i.name + ' (' + size(i.size) + ', sent to ' + [...i.people.values()].filter((p) => p.stage === 'done').length + ' of ' + i.people.size + ')';
    const end = { queued: 'waiting', offered: i.mine ? 'waiting' : 'not accepted yet', moving: i.mine ? 'sending' : 'receiving',
      done: i.mine ? 'sent' : 'received', failed: i.mine ? 'not sent' : 'not received', cancelled: 'cancelled' }[i.stage];
    return 'File: ' + i.name + ' (' + size(i.size) + ', ' + end + ')';
  }
  if (!i.mine || i.copy || i.state === 'delivered') return i.text;
  return i.text + (i.state === 'failed' ? ' (not sent: ' + i.why + ')' : ' (not delivered yet)');
}

const bytes = (s) => new TextEncoder().encode(s).length;

export function randomHex(n) {
  const b = crypto.getRandomValues(new Uint8Array(n));
  return [...b].map((x) => x.toString(16).padStart(2, '0')).join('');
}

// Kept is what stays on the device.
class Kept {
  constructor(storage) { this.storage = storage; }
  get(key, otherwise) {
    try {
      return JSON.parse(this.storage.getItem('websip.' + key)) ?? otherwise;
    } catch (e) {
      return otherwise;
    }
  }
  set(key, value) {
    if (value === null) this.storage.removeItem('websip.' + key);
    else this.storage.setItem('websip.' + key, JSON.stringify(value));
  }
}

export class Model {
  // net has ask and tell. on has changed(), alert(number, kind) for something
  // that asks for attention, and call(event) for the audio: 'early', 'up' and
  // 'ended'. courier has newKeys, sendFile and receiveFile.
  constructor({ storage, net, on, courier, now = Date.now }) {
    this.courier = courier;
    this.kept = new Kept(storage);
    this.net = net;
    this.on = on;
    this.now = now;

    this.device = this.kept.get('device', null);
    if (!this.device) {
      this.device = randomHex(16);
      this.kept.set('device', this.device);
    }
    this.account = this.kept.get('account', null); // number, key, email, username
    this.contacts = this.kept.get('contacts', []); // number, username, and the name they have here
    this.usernames = new Map(this.contacts.map((c) => [c.number, c.username || ''])); // of everybody heard of
    this.asked = new Set(); // whose username was asked for since logging in
    this.blocked = new Set();
    this.devices = []; // where the account is logged in: device, label, seen, here
    this.online = new Set();
    this.chats = new Map();
    this.viewing = null; // the number whose chat is being looked at
    this.call = null;
    this.line = null; // the outside line: address, account, state, detail
    this.loggedIn = false;
    this.lastTyping = new Map();
    this.seen = new Set(); // messages shown already, the newest last
    this.over = null; // the last call that ended here
    this.retrying = new Map();
  }

  // ------------------------------------------------------------- account --

  // upgrade makes numbers of nine digits of those from before they began with
  // the server.
  upgrade(server) {
    const longer = (n) => (/^\d{6}$/.test(n) ? server + n : n);
    if (this.account) this.account.number = longer(this.account.number);
    for (const c of this.contacts) c.number = longer(c.number);
  }

  login() {
    const { number, key } = this.account;
    return this.net.ask({ type: 'login', number, key, device: this.device })
      .then((a) => { this.entered(a); return a; });
  }

  askCode(email) {
    return this.net.ask({ type: 'email', email, device: this.device });
  }

  // confirm logs in with a code. An address that has no account yet needs a
  // username as well, and the server says so.
  confirm(email, code, label, username = '') {
    return this.net.ask({ type: 'confirm', email, code, device: this.device, label, ...(username && { username }) })
      .then((a) => {
        this.account = { number: a.number, key: a.key };
        this.entered(a);
        return a;
      });
  }

  // changeEmail gives this account another address, with a code that was sent
  // there.
  changeEmail(email, code) {
    return this.net.ask({ type: 'confirm', email, code }).then((a) => {
      this.account.email = a.email;
      this.kept.set('account', this.account);
      this.on.changed();
    });
  }

  // rename takes another username. The number stays, so nobody loses anybody.
  rename(username) {
    return this.net.ask({ type: 'username', username }).then((a) => {
      this.account.username = a.username;
      this.kept.set('account', this.account);
      this.on.changed();
    });
  }

  // about is the account as the server has it.
  about(a) {
    this.account = { number: this.account.number, key: this.account.key, email: a.email, username: a.username };
    this.kept.set('account', this.account);
    this.blocked = new Set(a.blocked.map((b) => b.number));
    for (const b of a.blocked) this.called(b.number, b.username);
    this.devices = a.devices;
  }

  entered(a) {
    this.about(a);
    this.line = a.line || null;
    this.loggedIn = true;
    this.online.clear();
    this.sendContacts();
    this.asked.clear();
    for (const c of this.contacts) if (!c.username && validNumber(c.number)) this.refresh(c.number);
    this.reconcileCall(a.call);
    for (const number of this.chats.keys()) {
      this.flush(number);
      this.offerAgain(number);
    }
    this.requeue(a.queued || []);
    this.on.changed();
  }

  // offerAgain is for the server, which forgets what is on offer when this
  // connection goes. The others still have it.
  offerAgain(number) {
    for (const f of this.files(number)) {
      if (f.mine && f.stage === 'offered' && f.state === 'delivered') this.offer(number, f, true).catch(() => {});
    }
  }

  // requeue ends what is not in a queue any more. Only files for a group are.
  requeue() {}

  // lost is the connection being gone. A call goes on: the server keeps it for
  // a while, and login says whether it is still there.
  lost() {
    this.loggedIn = false;
    this.online.clear();
    for (const chat of this.chats.values()) chat.typing = 0;
    this.on.changed();
  }

  // logout forgets the account here, because it is gone or was logged out.
  logout() {
    this.account = null;
    this.loggedIn = false;
    this.line = null;
    for (const number of this.chats.keys()) {
      for (const f of this.files(number)) this.endFile(f, 'failed');
    }
    this.kept.set('account', null);
    this.online.clear();
    this.endCall('failed');
    this.on.changed();
  }

  deleteAccount() {
    return this.net.ask({ type: 'delete', key: this.account.key }).then(() => this.wipe());
  }

  // removeDevice logs out one of the devices, which can be this one.
  removeDevice(d) {
    return this.net.ask({ type: 'device-remove', device: d.device }).then(() => {
      if (d.here) this.wipe();
      else this.devices = this.devices.filter((x) => x !== d);
      this.on.changed();
    });
  }

  // wipe leaves nothing of the account on this device.
  wipe() {
    this.logout();
    this.chats.clear();
    this.viewing = null;
    this.contacts = [];
    this.usernames.clear();
    this.kept.set('contacts', null);
  }

  // ------------------------------------------------------------ contacts --

  contact(number) { return this.contacts.find((c) => c.number === number); }

  // called keeps what somebody's username is now.
  called(number, username) {
    if (!username) return;
    this.usernames.set(number, username);
    const c = this.contact(number);
    if (c && c.username !== username) {
      c.username = username;
      this.kept.set('contacts', this.contacts);
    }
  }

  // label is how to show who somebody is: a username, or a telephone number.
  label(id) {
    if (isOutside(id)) return id.slice(TEL.length) || 'Unknown number';
    return this.usernames.get(id) || 'Unknown user';
  }

  // lookup finds somebody in the telephone book of the server, by a username or
  // by a number, and returns their number.
  lookup(who) {
    return this.net.ask({ type: 'lookup', who }).then((a) => {
      this.called(a.number, a.username);
      return a.number;
    });
  }

  // refresh asks what somebody is called now, once for each time logged in.
  // Those who are online have said so themselves.
  refresh(number) {
    if (!this.loggedIn || isOutside(number) || this.online.has(number) || this.asked.has(number)) return;
    this.asked.add(number);
    this.lookup(number).then(() => this.on.changed(), () => {});
  }

  // name is what to call somebody: what they are called on this device, or else
  // their username. Somebody who calls from outside can come with a name.
  name(number) {
    const c = this.contact(number);
    const chat = this.chats.get(number);
    return (c && c.name) || (chat && chat.theirs) || this.label(number);
  }

  // short is the name as one would say it, where the whole of it is in view
  // already.
  short(number) {
    const name = this.name(number);
    return /^[\d+*# ]+$/.test(name) || isOutside(number) ? name : name.split(/\s+/)[0];
  }

  saveContact(number, name) {
    const c = this.contact(number);
    if (c) c.name = name.trim();
    else {
      this.contacts.push({ number, name: name.trim(), username: this.usernames.get(number) || '' });
      this.sendContacts();
    }
    this.kept.set('contacts', this.contacts);
    this.on.changed();
  }

  removeContact(number) {
    this.contacts = this.contacts.filter((c) => c.number !== number);
    this.online.delete(number);
    this.kept.set('contacts', this.contacts);
    this.sendContacts();
    this.on.changed();
  }

  sendContacts() {
    if (!this.loggedIn) return;
    this.net.ask({ type: 'watch', numbers: this.contacts.map((c) => c.number).filter(validNumber) }).catch(() => {});
  }

  // block also closes the chat, but not before the server has agreed, or it
  // would be gone with nobody blocked. A call has ended by then, and a caller
  // who was ringing has not been told.
  block(number, on = true) {
    return this.net.ask({ type: on ? 'block' : 'unblock', number }).then(() => {
      if (on) {
        this.blocked.add(number);
        this.close(number);
      } else this.blocked.delete(number);
      this.on.changed();
    });
  }

  // --------------------------------------------------------------- chats --

  chat(number) {
    let chat = this.chats.get(number);
    if (!chat) {
      chat = { number, theirs: '', items: [], unread: 0, typing: 0, at: this.now() };
      this.chats.set(number, chat);
    }
    return chat;
  }

  view(number) {
    this.viewing = number;
    const chat = this.chats.get(number);
    if (chat) chat.unread = 0;
    this.refresh(number);
    this.on.changed();
  }

  add(number, item) {
    const chat = this.chat(number);
    chat.at = item.at = this.now();
    chat.items.push(item);
    return chat;
  }

  // transcript is a chat as a text file, for somebody who wants to keep it. Every
  // line of a message after the first is indented, so that nobody can write
  // something that looks like a message of somebody else.
  transcript(number) {
    const chat = this.chats.get(number);
    const now = stamp(this.now());
    const lines = [...this.titleOf(number), 'Saved on ' + now.day + ' at ' + now.time];
    let day = '';
    for (const i of chat ? chat.items : []) {
      const at = stamp(i.at);
      if (at.day !== day) lines.push('', day = at.day, '');
      const by = i.kind === 'call' || i.kind === 'note' ? '' : (i.mine ? this.account.username : this.sayer(number, i)) + ': ';
      lines.push('[' + at.time + '] ' + by + told(i).split(/\r\n|[\n\r\v\f\x85\u2028\u2029]/).join('\n        '));
    }
    return { name: 'websip ' + this.fileNameOf(number) + ' ' + now.day + ' ' + now.time.replace(':', '') + '.txt', text: lines.join('\n') + '\n' };
  }

  // titleOf, fileNameOf and sayer are what a saved chat says of who is in it.
  titleOf(number) {
    const name = this.name(number), label = this.label(number);
    return ['Chat of ' + this.account.username + ' with ' + name + (name === label ? '' : ' (' + label + ')')];
  }

  fileNameOf(number) { return this.label(number); }

  sayer(number) { return this.name(number); }

  // undelivered is what this device still has to see to. What was said on
  // another device is up to that one.
  undelivered(number) {
    const chat = this.chats.get(number);
    return chat ? chat.items.filter((i) => i.mine && !i.copy && (i.kind === 'text' || (i.kind === 'file' && i.stage === 'offered')) &&
      i.state !== 'delivered' && i.state !== 'failed') : [];
  }

  // send returns what is wrong with a text, if anything.
  send(number, text) {
    text = text.trim();
    if (!text) return '';
    if (bytes(text) > MAX_TEXT) return 'That message is too long. Send it in parts.';
    const item = { kind: 'text', mine: true, text, msg: randomHex(8), state: 'sending' };
    this.add(number, item);
    this.lastTyping.delete(number);
    this.transmit(number, item);
    this.on.changed();
    return '';
  }

  transmit(number, item) {
    if (!this.loggedIn) return; // goes along after logging in
    const sent = item.kind === 'file' ? this.offer(number, item) :
      this.net.ask({ type: 'message', to: number, msg: item.msg, text: item.text });
    sent.then(() => {
      if (item.state === 'sending') item.state = 'sent';
      this.on.changed();
    }, (e) => this.refused(number, item, e));
  }

  // refused is the server not taking something, for now or at all.
  refused(number, item, e) {
    if (item.state === 'delivered' || e.code === 'offline') return;
    if (e.code === 'limit' || e.code === 'failed') {
      this.retryLater(number);
      return;
    }
    item.state = 'failed';
    item.why = e.message;
    if (item.kind === 'file') this.endFile(item, 'failed');
    this.on.changed();
  }

  // flush sends again all that has not been confirmed. The other side shows a
  // message once, however often it comes.
  flush(number) {
    for (const item of this.undelivered(number)) this.transmit(number, item);
  }

  retryLater(number) {
    if (this.retrying.has(number)) return;
    this.retrying.set(number, setTimeout(() => {
      this.retrying.delete(number);
      this.flush(number);
    }, RETRY_AFTER));
  }

  typing(number) {
    const now = this.now();
    if (!this.chats.has(number) || now - (this.lastTyping.get(number) || 0) < TYPING_EVERY) return;
    this.lastTyping.set(number, now);
    this.tellTyping(number);
  }

  tellTyping(number) { this.net.tell({ type: 'typing', to: number }); }

  forget(number) { this.net.tell({ type: 'forget', to: number }); }

  isTyping(number) {
    const chat = this.chats.get(number);
    return !!chat && chat.typing > this.now();
  }

  // close removes a chat, and with it everything that was said.
  close(number) {
    const chat = this.chats.get(number);
    if (this.call && this.call.number === number) this.hangUp();
    if (!chat) return;
    const waiting = this.undelivered(number).length > 0;
    for (const f of this.files(number)) this.cancelFile(number, f);
    clearTimeout(this.retrying.get(number));
    this.retrying.delete(number);
    this.lastTyping.delete(number);
    chat.items.length = 0;
    this.chats.delete(number);
    if (waiting) this.forget(number);
    this.on.changed();
  }

  // ------------------------------------------------------- from the server --

  message(m) {
    if (m.type !== 'account') this.called(m.from || m.to || m.number, m.username);
    switch (m.type) {
      case 'username': break; // and that was all
      case 'presence':
        if (m.online) this.online.add(m.number);
        else {
          this.online.delete(m.number);
          const chat = this.chats.get(m.number);
          if (chat) chat.typing = 0;
        }
        break;
      case 'message': this.received(m); break;
      case 'sent': this.said(m); break;
      case 'received': this.delivered(m); break;
      case 'waiting': {
        const item = this.find(m.to, m.msg);
        if (item && item.state !== 'delivered') item.state = 'waiting';
        break;
      }
      case 'ready': this.flush(m.number); break;
      case 'typing': {
        const chat = this.chats.get(m.from);
        if (chat) {
          chat.typing = this.now() + TYPING_LASTS;
          setTimeout(() => this.on.changed(), TYPING_LASTS + 50);
        }
        break;
      }
      case 'file-offer': this.offered(m); break;
      case 'file-accept': {
        const f = this.file(m.from, m.file, true);
        if (f && (f.stage === 'offered' || f.stage === 'queued')) {
          f.theirs = m.pub;
          if (m.queued) f.stage = 'queued';
          else this.moving(f);
        }
        break;
      }
      case 'file-go': this.carry(m); break;
      case 'file-cancel': {
        const f = this.file(m.from, m.file);
        if (f) this.endFile(f, m.reason === 'failed' || m.reason === 'elsewhere' ? m.reason : 'cancelled');
        break;
      }
      case 'line': this.line = m.address ? m : null; break;
      case 'account': {
        const was = this.devices.length;
        this.about(m);
        if (this.devices.length > was) this.on.joined(this.devices.at(-1));
        break;
      }
      case 'incoming': this.incoming(m); break;
      case 'call-state': this.callState(m); break;
      case 'mute':
        if (this.call && this.call.id === m.call) this.call.themMuted = !!m.muted;
        break;
      default: return;
    }
    this.on.changed();
  }

  find(number, msg) {
    const chat = this.chats.get(number);
    return chat && chat.items.find((i) => i.mine && i.msg === msg);
  }

  // first confirms that something has arrived, and reports whether it is new.
  first(from, msg) {
    this.net.tell({ type: 'received', to: from, msg });
    return this.fresh(from + ' ' + msg);
  }

  fresh(key) {
    if (this.seen.has(key)) return false;
    this.seen.add(key);
    if (this.seen.size > 500) this.seen.delete(this.seen.keys().next().value);
    return true;
  }

  received(m) {
    if (!this.first(m.from, m.msg)) return;
    const chat = this.add(m.from, { kind: 'text', mine: false, text: m.text });
    chat.typing = 0;
    this.attention(chat, 'message');
  }

  // said is a message that was sent from another device of this account. It can
  // come again, when that one sends it again.
  said(m) {
    if (!this.fresh('> ' + m.to + ' ' + m.msg)) return;
    const chat = this.add(m.to, { kind: 'text', mine: true, copy: true, text: m.text, msg: m.msg, state: 'sent' });
    chat.unread = 0; // whoever answers has read it
  }

  delivered(m) {
    const item = this.find(m.from, m.msg);
    if (item) item.state = 'delivered';
  }

  // attention counts something as unread, unless it is being looked at.
  attention(chat, kind, from = chat.number) {
    const seen = this.on.alert(chat.number, kind, from);
    if (!seen) chat.unread++;
  }

  // --------------------------------------------------------------- files --
  //
  // A file is an item with a stage: offered, queued, moving, done, failed,
  // cancelled, or elsewhere when another device of this account took it. It is
  // queued when it was accepted and others in a group get it first.
  // Until the offer has arrived it is sent again like any message.

  files(number) {
    const chat = this.chats.get(number);
    return chat ? chat.items.filter((i) => i.kind === 'file') : [];
  }

  // filesWith is every transfer with somebody, where a group has one for each.
  filesWith(number) { return this.files(number); }

  file(number, id, mine) {
    return this.filesWith(number).find((f) => f.msg === id && (mine === undefined || f.mine === mine));
  }

  // busyFiles are those that closing would cut off.
  busyFiles(number) { return this.files(number).filter((f) => f.stage === 'offered' && f.mine || f.stage === 'queued' || f.stage === 'moving'); }

  async sendFile(number, blob) {
    const keys = await this.courier.newKeys();
    const item = {
      kind: 'file', mine: true, msg: randomHex(8), name: blob.name, size: blob.size, blob, keys,
      state: 'sending', stage: 'offered', got: 0,
    };
    this.add(number, item);
    this.transmit(number, item);
    this.on.changed();
  }

  offer(number, f, known = false) {
    return this.net.ask({
      type: 'file-offer', to: number, file: f.msg, name: f.name, size: f.size, pub: f.keys.pub, ...(known && { known }),
    });
  }

  offered(m) {
    if (!this.first(m.from, m.file)) return;
    const chat = this.add(m.from, {
      kind: 'file', mine: false, msg: m.file, name: m.name, size: m.size, theirs: m.pub, stage: 'offered', got: 0,
    });
    this.attention(chat, 'message');
  }

  async acceptFile(number, f) {
    if (f.stage !== 'offered') return;
    f.keys = f.keys || await this.courier.newKeys();
    this.moving(f);
    this.on.changed();
    try {
      const a = await this.net.ask({ type: 'file-accept', to: f.from || number, file: f.msg, pub: f.keys.pub });
      if (a.queued && f.stage === 'moving' && !f.carrier) {
        clearTimeout(f.timer);
        f.stage = 'queued';
        this.on.changed();
      }
    } catch (e) {
      clearTimeout(f.timer);
      if (f.stage !== 'moving') return; // another device was faster
      f.stage = e.code === 'no-file' ? 'cancelled' : 'offered';
      this.on.changed();
      if (e.code !== 'no-file') throw e;
    }
  }

  moving(f) {
    f.stage = 'moving';
    f.began = this.now();
    f.timer = setTimeout(() => {
      this.endFile(f, 'failed');
      this.on.changed();
    }, JOIN_WITHIN);
  }

  carry(m) {
    // Who is sent a token for which side follows from whose file it is. The
    // same id on both sides would be a client that picks them badly.
    const f = this.filesWith(m.with).find((x) => x.msg === m.file && (x.stage === 'moving' || x.stage === 'queued') && !x.carrier);
    if (!f) return;
    if (f.stage === 'queued') this.moving(f);
    clearTimeout(f.timer);
    const progress = (n) => { f.got = Math.max(0, n); };
    const common = { token: m.token, keys: f.keys, theirs: f.theirs, file: f.msg, progress };
    f.carrier = f.mine ? this.courier.sendFile({ ...common, blob: f.blob }) :
      this.courier.receiveFile({ ...common, size: f.size });
    f.carrier.done.then((blob) => {
      if (f.stage !== 'moving') return;
      f.stage = 'done';
      f.got = f.size;
      f.blob = f.mine ? null : blob;
      f.keys = null;
      if (!f.mine) this.on.saved(f);
      this.fileOver(f);
      this.on.changed();
    }, () => {
      this.endFile(f, 'failed');
      this.on.changed();
    });
  }

  // endFile is a file not arriving.
  endFile(f, stage) {
    if (!underWay(f)) return;
    clearTimeout(f.timer);
    f.stage = stage;
    f.blob = f.keys = null;
    if (f.carrier) f.carrier.stop();
    this.fileOver(f);
  }

  // fileOver is after a file has arrived or ended.
  fileOver() {}

  cancelFile(number, f) {
    if (!underWay(f)) return;
    this.net.tell({ type: 'file-cancel', to: f.from || number, file: f.msg });
    this.endFile(f, 'cancelled');
    this.on.changed();
  }

  // --------------------------------------------------------- outside line --

  // canDialOut reports whether the line works now.
  canDialOut() { return !!this.line && (this.line.state === 'registered' || this.line.state === 'outbound'); }

  // setLine attaches a SIP account. The password goes beside it, so that it
  // needs no quoting.
  setLine({ server, user, password, login, port, transport, incoming }) {
    const account = '<sip:' + user + '@' + server + (port ? ':' + port : '') + ';transport=' + transport + '>' +
      (login ? ';auth_user=' + login : '') + ';regint=' + (incoming ? 300 : 0);
    return this.net.ask({ type: 'line-set', account, password });
  }

  removeLine() {
    return this.net.ask({ type: 'line-remove' }).then(() => {
      this.line = null;
      this.on.changed();
    });
  }

  digits(digits) {
    if (this.call && this.call.id) this.net.ask({ type: 'digits', call: this.call.id, digits }).catch(() => {});
  }

  // --------------------------------------------------------------- calls --

  mute(muted) {
    if (!this.call) return;
    this.call.muted = muted;
    this.tellMuted();
    this.on.changed();
  }

  // tellMuted lets the other side see it. The telephone network has no way to.
  tellMuted() {
    const call = this.call;
    if (call.id && !isOutside(call.number)) this.net.tell({ type: 'mute', call: call.id, muted: call.muted });
  }

  // dial starts a call. The microphone has to be open already.
  dial(number) {
    const call = { id: null, number, incoming: false, state: 'dialing', since: 0, muted: false };
    this.call = call;
    this.chat(number);
    this.on.changed();
    const to = isOutside(number) ? { to: number.slice(TEL.length), via: 'line' } : { to: number };
    return this.net.ask({ type: 'call', ...to }).then((a) => {
      if (this.call !== call) { // given up on before it had begun
        this.net.ask({ type: 'hangup', call: a.call }).catch(() => {});
        return;
      }
      call.id = a.call;
      call.state = 'ringing';
      this.on.changed();
    }, (e) => {
      if (this.call === call) this.drop();
      throw e;
    });
  }

  incoming(m) {
    if (this.call && this.call.id === m.call) {
      this.call.unsure = false;
      return;
    }
    if (m.call === this.over) { // declined while there was no connection
      this.net.ask({ type: 'decline', call: m.call }).catch(() => {});
      return;
    }
    if (this.call) this.endCall('failed'); // one that the server has no more
    const number = m.via === 'line' ? outsideId(m.from) : m.from;
    this.call = { id: m.call, number, incoming: true, state: 'incoming', since: 0, muted: false };
    this.chat(number).theirs = m.name || '';
    this.on.alert(number, 'call');
  }

  answer() {
    const call = this.call;
    if (!call || call.state !== 'incoming') return Promise.resolve();
    return this.net.ask({ type: 'answer', call: call.id });
  }

  hangUp() {
    const call = this.call;
    if (!call) return;
    if (call.id) {
      const type = call.state === 'incoming' ? 'decline' : 'hangup';
      this.net.ask({ type, call: call.id }).catch(() => {});
    }
    this.endCall(call.state === 'incoming' ? 'declined' : 'hangup', true);
    this.on.changed();
  }

  // doneRinging is whether a call that rang here was answered or is over, also
  // if another device did that.
  doneRinging(id) {
    return !!id && (this.over === id || (!!this.call && this.call.id === id && this.call.state === 'up'));
  }

  callState(m) {
    const call = this.call;
    // The answer to a call comes before anything else about it, so one with
    // another id is over here already.
    if (!call || call.id !== m.call) return;
    if (m.state === 'ended') {
      this.endCall(m.reason, false, m.detail);
      return;
    }
    if (m.codec) call.codec = m.codec;
    if (m.state === 'up') {
      if (call.state !== 'up') call.since = this.now();
      call.state = 'up';
      call.themMuted = !!m.muted;
      this.on.call('up');
      return;
    }
    call.state = m.state;
    if (m.early) {
      call.early = true; // the other side makes its own ringing tone
      this.on.call('early');
    }
  }

  // reconcileCall brings the call here in line with what login said.
  reconcileCall(there) {
    const call = this.call;
    if (there && there.call === this.over) { // ended while there was no connection
      this.net.ask({ type: 'hangup', call: there.call }).catch(() => {});
      there = null;
    }
    if (there) {
      const number = there.via === 'line' ? outsideId(there.number) : there.number;
      this.called(number, there.username);
      if (call && call.id === there.call) {
        if (there.state === 'up' && call.state !== 'up') call.since = this.now();
        call.state = there.state;
      } else {
        if (call) this.endCall('failed');
        this.call = {
          id: there.call, number, incoming: there.incoming,
          state: there.state, since: this.now(), muted: false,
        };
        this.chat(number).theirs = there.name || '';
      }
      this.call.codec = there.codec;
      this.call.themMuted = !!there.muted;
      // The server may have missed a change, and a page that was reloaded is not
      // muted any more.
      if (there.state === 'up') this.tellMuted();
      this.call.early = !!there.early;
      if (there.state === 'up' || there.early) this.on.call(there.state === 'up' ? 'up' : 'early');
      return;
    }
    if (!call) return;
    if (call.state !== 'incoming') {
      this.endCall('failed');
      return;
    }
    // One that still rings is announced again right after this.
    call.unsure = true;
    setTimeout(() => {
      if (this.call === call && call.unsure) {
        this.endCall('no-answer');
        this.on.changed();
      }
    }, 2000);
  }

  lasting(since) { return clock(this.now() - since); }

  endCall(reason, here = false, detail = '') {
    const call = this.call;
    if (!call) return;
    const was = call.state;
    this.drop();
    const lasted = was === 'up' ? this.lasting(call.since) : '';
    const missed = was === 'incoming' && !here;
    const elsewhere = missed && reason === 'elsewhere';
    let label;
    if (was === 'up') label = reason === 'failed' ? 'Call lost' : reason === 'moved' ? 'Call moved' : call.group ? 'Group call' : 'Voice call';
    else if (elsewhere) label = 'Answered on another device';
    else if (missed) label = reason === 'declined' ? 'Declined call' : 'Missed call';
    else if (was === 'incoming') label = 'Declined call';
    else {
      label = {
        busy: 'Busy', declined: 'Call declined', 'no-answer': 'No answer', hangup: 'Cancelled call',
      }[reason] || 'Call failed' + (detail ? ' (' + detail + ')' : '');
    }
    const chat = this.add(call.number, { kind: 'call', label, lasted, missed: label === 'Missed call' });
    if (label === 'Missed call') this.attention(chat, 'missed', call.from);
  }

  // drop is the end of a call without a trace of it in the chat.
  drop() {
    this.over = this.call.id;
    this.call = null;
    this.on.call('ended');
  }
}
