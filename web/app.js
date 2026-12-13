// The page: it shows what the model knows and passes on what people do.

import { Connection } from './connection.js';
import {
  Model, validNumber, validUsername, typedUsername, clock, links, isOutside, outsideId, outsideNumber, validOutside,
} from './model.js';
import * as courier from './files.js';
import { CallAudio, canCall } from './audio.js';
import { Ringer } from './ring.js';
import { Push } from './push.js';

const $ = (id) => document.getElementById(id);

// h makes an element. Text goes in as text, so nothing anybody sends is markup.
function h(tag, props = {}, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props)) {
    if (k in el && k !== 'role') el[k] = v;
    else if (v !== undefined) el.setAttribute(k, v);
  }
  el.append(...children.filter((c) => c !== null && c !== ''));
  return el;
}

function icon(name) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  const use = document.createElementNS('http://www.w3.org/2000/svg', 'use');
  use.setAttribute('href', '#i-' + name);
  svg.append(use);
  return svg;
}

// -------------------------------------------------------------- the pieces --

let server = { lines: false, maxFile: 0 }; // what it can do, as it says itself

const connection = new Connection(
  (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/ws',
  {
    hello(m) {
      Object.assign(audio.settings, m.audio);
      server = m;
      model.upgrade(m.server);
      if (model.account) login();
      else if (screen === 'wait') show('email');
    },
    message: (m) => model.message(m),
    audio: (buffer) => audio.receive(buffer),
    lost: () => model.lost(),
    taken() {
      model.lost();
      model.endCall('moved');
      show('window');
    },
    outdated() {
      // Once, because a server that is behind on its own page would have this
      // go on for ever.
      const tried = sessionStorage.getItem('websip.reloaded');
      sessionStorage.setItem('websip.reloaded', '1');
      if (!tried) location.reload();
      else wait('This page and the server do not go together. Try again later.');
    },
  },
);

const audio = new CallAudio((buffer, ceiling) => connection.audio(buffer, ceiling));
const ringer = new Ringer();

const model = new Model({
  storage: localStorage,
  net: connection,
  courier: {
    newKeys: courier.newKeys,
    sendFile: (f) => courier.sendFile({ ...f, rate: server.fileRate, url: connection.url.replace(/\/ws$/, '/file') }),
    receiveFile: (f) => courier.receiveFile({ ...f, url: connection.url.replace(/\/ws$/, '/file') }),
  },
  on: {
    changed: () => paint(),
    alert,
    saved: (f) => save(f),
    joined: (d) => toast('You are now logged in on ' + (d.label || 'another device') + ' as well.'),
    call(event) {
      if (event === 'ended') {
        audio.stop();
        return;
      }
      audio.codec = model.call.codec || 'opus';
      // The telephone network may take silence for a call that was lost, and
      // keypad tones travel in the place of audio.
      audio.leaveOutSilence(!isOutside(model.call.number));
      audio.restarted(); // the other side may be a page that was reloaded
      if (!audio.up) audio.start().then(paint, () => paint());
    },
  },
});

const push = new Push(model.device, () => connection.wake(), (call) => model.doneRinging(call));

// ------------------------------------------------------------- the screens --

let screen = 'wait';
let email = '';
let confirmed = ''; // the code that was right, while a username is being chosen

function show(name) {
  screen = name;
  document.body.dataset.screen = name;
  const first = { email: 'email', code: 'code', username: 'username' }[name];
  if (first) $(first).focus();
  paint();
}

function wait(text) {
  $('wait-text').textContent = text;
  show('wait');
}

function problem(where, text) {
  const el = $(where + '-problem');
  el.replaceChildren(icon('warn'), h('span', {}, text));
  el.hidden = !text;
}

// gone is this device having no account any more.
function gone(why) {
  push.forget().catch(() => {});
  show('email');
  problem('email', why);
}

async function login() {
  try {
    await model.login();
    show('main');
    push.arrange().then(paint, paint);
  } catch (e) {
    if (e.code === 'login') {
      model.logout();
      gone('You are logged out here. Confirm your email address to log in again.');
    } else if (e.code !== 'offline') {
      setTimeout(() => { if (connection.open && !model.loggedIn) login(); }, 10000);
      if (screen === 'wait') wait(e.message);
    }
  }
}

// busy keeps a button from being pressed twice.
async function busy(button, work) {
  if (button.dataset.busy) return;
  button.dataset.busy = '1';
  try {
    await work();
  } finally {
    delete button.dataset.busy;
  }
}

const looksLikeEmail = (s) => /^[^@\s]+@[^@\s]+\.[^@\s]+$/.test(s.trim());

$('email').oninput = () => {
  $('email-send').disabled = !looksLikeEmail($('email').value);
  problem('email', '');
};

const noMail = 'We could not send the mail. Check the address, or try again later.';

$('email-form').onsubmit = (e) => {
  e.preventDefault();
  const address = $('email').value.trim();
  if (!looksLikeEmail(address)) return;
  busy($('email-send'), async () => {
    try {
      await model.askCode(address);
      email = address;
      $('code-email').textContent = address;
      setCode('');
      $('code-again').textContent = 'Send a new code';
      show('code');
    } catch (err) {
      problem('email', err.code === 'mail' ? noMail : err.message);
    }
  });
};

const wrongCode = (left) => (!left ? 'That code does not work any more. Send a new one.' :
  'That is not the code we sent. You can try ' + (left === 1 ? 'once more.' : left + ' more times.'));

function setCode(text) {
  const code = text.toUpperCase().replace(/[^A-Z]/g, '').slice(0, 6);
  $('code').value = code;
  $('code-confirm').disabled = code.length !== 6;
  $('code-cells').classList.remove('wrong');
  problem('code', '');
  cells($('code-cells'), code);
}

function cells(el, text) {
  el.replaceChildren(...[0, 1, 2, 3, 4, 5].map((i) => h('span', {
    className: (i === 3 ? 'half ' : '') + (text[i] ? 'set' : i === text.length ? 'next' : ''),
  }, text[i] || '')));
}

$('code').oninput = () => setCode($('code').value);
$('code-back').onclick = $('code-change').onclick = () => show('email');

$('code-again').onclick = () => busy($('code-again'), async () => {
  try {
    await model.askCode(email);
    setCode('');
    $('code-again').textContent = 'New code sent';
    $('code').focus();
  } catch (err) {
    problem('code', err.code === 'mail' ? noMail : err.message);
  }
});

$('code-form').onsubmit = (e) => {
  e.preventDefault();
  const code = $('code').value;
  if (code.length !== 6) return;
  busy($('code-confirm'), async () => {
    try {
      await model.confirm(email, code, thisDevice());
      entered();
    } catch (err) {
      if (err.code === 'no-username') {
        confirmed = code;
        $('username').value = '';
        $('username-take').disabled = true;
        problem('username', '');
        show('username');
        return;
      }
      if (err.code !== 'code') {
        problem('code', err.message);
        return;
      }
      $('code-cells').classList.add('wrong');
      $('code-confirm').disabled = true;
      problem('code', wrongCode(err.answer.left));
    }
  });
};

// thisDevice is what this browser is called in the list of devices.
function thisDevice() {
  const agent = navigator.userAgent;
  const first = (all) => (all.find(([, pattern]) => pattern.test(agent)) || [''])[0];
  const browser = first([['Edge', /Edg/], ['Opera', /OPR/], ['Firefox', /Firefox|FxiOS/], ['Chrome', /Chrome|CriOS/], ['Safari', /Safari/]]);
  const system = first([['Android', /Android/], ['iPhone', /iPhone/], ['iPad', /iPad/], ['Windows', /Windows/], ['macOS', /Mac OS/], ['Linux', /Linux/]]);
  return (browser || 'Browser') + (system && ' on ' + system);
}

// entered is being logged in with a code.
function entered() {
  $('email').value = '';
  confirmed = '';
  show('main');
  push.arrange().then(paint, paint);
}

// wrongUsername says why a username cannot be taken, if it cannot.
function wrongUsername(name) {
  if (validUsername(name)) return '';
  if (name.length < 3 || name.length > 20) return 'A username has 3 to 20 characters.';
  return /^[a-z]/.test(name) ? 'Use only the letters a to z, digits, - and _.' : 'A username begins with a letter.';
}

$('username').oninput = () => {
  const name = typedUsername($('username').value);
  problem('username', name.length < 3 ? '' : wrongUsername(name));
  $('username-take').disabled = !!wrongUsername(name);
};

$('username-form').onsubmit = (e) => {
  e.preventDefault();
  const name = typedUsername($('username').value);
  if (wrongUsername(name)) return;
  // Asked now, because it takes a click and this is the last one there has to be.
  push.ask().catch((err) => console.warn('push:', err.message)).then(paint);
  busy($('username-take'), async () => {
    try {
      await model.confirm(email, confirmed, thisDevice(), name);
      entered();
    } catch (err) {
      if (err.code === 'code') {
        show('code');
        setCode('');
        problem('code', 'That code does not work any more. Send a new one.');
      } else problem('username', err.message);
    }
  });
};

$('window-here').onclick = () => {
  wait('Connecting…');
  connection.start();
};

for (const b of document.querySelectorAll('[data-copy]')) {
  b.onclick = async () => {
    await navigator.clipboard.writeText(model.account.username);
    toast('Your username is copied.');
  };
}
for (const b of document.querySelectorAll('[data-share]')) {
  b.hidden = !navigator.share;
  b.onclick = () => navigator.share({
    text: 'My websip username is ' + model.account.username, url: location.href,
  }).catch(() => {});
}

// ----------------------------------------------------------- the messenger --

const wide = matchMedia('(min-width: 760px)'); // as in style.css

let view = 'contacts'; // or chat, add, settings, line and blocked
let closed = null; // the number whose chat was closed and is still on screen
let drawn = ''; // what the log shows now

// looking reports whether somebody sees the chat with number.
const looking = (number) => screen === 'main' && view === 'chat' && model.viewing === number &&
  document.visibilityState === 'visible' && document.hasFocus();

// alert is the model asking for attention. It returns whether it has it already.
function alert(number, kind) {
  if (kind === 'call') {
    $('email-dialog').close();
    // The call is only shown in their chat, so that is where to be. What was being
    // typed to somebody else waits in that chat, and the rest of it must not go
    // to the caller.
    if (screen === 'main') {
      if (view !== 'chat' || model.viewing !== number) $('text').blur();
      open(number);
    }
    return true;
  }
  if (looking(number)) return true;
  const title = kind === 'missed' ? 'Missed call' : 'New message';
  if (!document.hasFocus()) {
    // The desktop app puts up a notification of its own, and then says so.
    const told = !dispatchEvent(new CustomEvent('websip-notice', { cancelable: true, detail: { title, body: model.name(number) } }));
    if (!told) push.show(title, model.name(number), 'message-' + number).catch(() => {});
  }
  return false;
}

function go(to) {
  closeMenu();
  if (to !== 'chat') {
    if (model.viewing) drafts.set(model.viewing, $('text').value);
    closed = null;
    model.viewing = null;
  }
  view = to;
  paint();
}

const drafts = new Map(); // like the chats: in memory, and gone with them

function open(number) {
  closeMenu();
  if (model.viewing !== number) {
    if (model.viewing) drafts.set(model.viewing, $('text').value);
    $('text').value = drafts.get(number) || '';
    closed = null;
  }
  view = 'chat';
  push.hush('message-' + number).catch(() => {});
  model.view(number);
  grow(); // only now, because it has no height while the chat is hidden
}

function paint() {
  if (screen !== 'main' || !model.account) {
    sounds();
    return;
  }
  $('main').dataset.view = view;
  $('chat').hidden = view !== 'chat';
  // In a window the settings are one page, and on a phone three.
  const settings = inSettings();
  $('settings').hidden = !settings;
  $('open-settings').setAttribute('aria-pressed', String(settings));
  $('add').hidden = view !== 'add';
  $('nobody').hidden = view !== 'contacts';
  $('tab-contacts').setAttribute('aria-current', view === 'contacts' ? 'page' : 'false');
  $('quick-out').hidden = !model.canDialOut();
  $('tab-settings').setAttribute('aria-current', view === 'settings' ? 'page' : 'false');

  $('me-number').textContent = model.account.username;
  $('me-dot').classList.toggle('on', model.loggedIn);
  $('me-state').textContent = model.loggedIn ? 'Online' : 'Connecting…';
  $('my-dot').classList.toggle('on', model.loggedIn);
  $('my-text').textContent = model.loggedIn ? model.account.username : 'Connecting…';

  paintPeople();
  paintPush();
  $('side').hidden = view !== 'chat';
  if (view === 'chat') paintChat();
  if (settings) {
    paintSettings();
    paintBlocked();
    paintLine();
  }
  if (view === 'add') paintAdding();
  sounds();
}

const inSettings = () => ['settings', 'line', 'blocked'].includes(view);

function paintPeople() {
  const byName = (a, b) => model.name(a).localeCompare(model.name(b));
  const there = (n) => !model.blocked.has(n); // those who are blocked are in the settings
  const chats = [...model.chats.values()].sort((a, b) => b.at - a.at).map((c) => c.number).filter(there);
  const rest = model.contacts.map((c) => c.number).filter((n) => !model.chats.has(n) && there(n)).sort(byName);
  const q = $('search').value.trim().toLowerCase();
  const wanted = (n) => !q || inCall(n) || model.name(n).toLowerCase().includes(q) || model.label(n).toLowerCase().includes(q);
  const groups = [
    ['Open chats', chats],
    ['Online', rest.filter((n) => model.online.has(n))],
    ['Offline', rest.filter((n) => !model.online.has(n) && !isOutside(n))],
    ['Outside line', rest.filter(isOutside)],
  ].map(([label, all]) => [label, all.filter(wanted)]).filter(([, all]) => all.length);

  const list = $('people');
  const focused = list.contains(document.activeElement) ? document.activeElement.dataset.number : null;
  const scroll = list.scrollTop;
  list.replaceChildren(...groups.flatMap(([label, all]) => [
    h('h3', { className: 'over' }, label + ' ', h('span', { className: 'wide-only' }, '— '), h('span', { className: 'much' }, String(all.length))),
    ...all.map(person),
  ]));
  if (!groups.length) {
    list.append(h('p', { role: 'status' }, q ? 'No contacts found' :
      'Nobody here yet. Add somebody by their username, or give them yours.'));
  }
  list.scrollTop = scroll;
  if (focused) {
    const again = list.querySelector('[data-number="' + focused + '"]');
    if (again) again.focus();
  }
}

// inCall is whether the call is with them. Their row says so, because it is the
// way back to the call from anywhere else.
const inCall = (number) => !!model.call && model.call.number === number;
const callTitle = () => ({ up: 'In call', incoming: 'Incoming call' }[model.call.state] || 'Calling…');
const callTag = () => ({ up: 'In call', incoming: 'Ringing' }[model.call.state] || 'Calling');

function person(number) {
  const chat = model.chats.get(number);
  const name = model.name(number);
  const b = h('button', {
    className: 'person', onclick: () => { open(number); if (wide.matches) $('text').focus(); },
    'aria-current': String(view === 'chat' && model.viewing === number),
  },
  isOutside(number) ? icon('call') : h('i', { className: 'dot' + (model.online.has(number) ? ' on' : '') }),
  h('span', { className: 'name' }, name),
  inCall(number) ? h('span', { className: 'calling' }, icon('call'), callTag()) : '',
  chat && chat.unread ? h('span', { className: 'count', role: 'img', 'aria-label': chat.unread + ' unread' }, String(chat.unread)) : '',
  name === model.label(number) ? '' : h('span', { className: 'num' }, model.label(number)));
  b.dataset.number = number;
  return b;
}

// ---- menus ----

let menu = null; // the one that is open: its button and its box

function closeMenu(back = false) {
  if (!menu) return;
  const { button, box } = menu;
  menu = null;
  box.hidden = true;
  button.setAttribute('aria-expanded', 'false');
  if (back) button.focus();
}

function menuOf(button, box) {
  const items = () => [...box.children].filter((el) => !el.hidden);
  button.onclick = () => {
    const opening = !menu || menu.box !== box;
    closeMenu();
    if (!opening) return;
    menu = { button, box };
    box.hidden = false;
    button.setAttribute('aria-expanded', 'true');
    items()[0].focus();
  };
  // Before what the item does, because that may take the focus somewhere.
  box.addEventListener('click', () => closeMenu(true), true);
  box.onkeydown = (e) => {
    const all = items();
    const at = all.indexOf(document.activeElement);
    const to = { ArrowDown: at + 1, ArrowUp: at - 1 + all.length, Home: 0, End: all.length - 1 }[e.key];
    if (to !== undefined) {
      e.preventDefault();
      all[to % all.length].focus();
    } else if (e.key === 'Escape') closeMenu(true);
    else if (e.key === 'Tab') closeMenu();
  };
}
menuOf($('chat-more'), $('chat-menu'));
menuOf($('my-number'), $('my-menu'));
document.addEventListener('pointerdown', (e) => {
  if (menu && !menu.box.contains(e.target) && !menu.button.contains(e.target)) closeMenu();
});

// ---- the chat ----

const time = (at) => new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false });
const day = (at) => new Date(at).toDateString();

function paintChat() {
  const number = model.viewing;
  const chat = model.chats.get(number);
  if (chat) closed = null;
  const contact = model.contact(number);
  const call = model.call;

  const blocked = model.blocked.has(number);
  const them = model.short(number);

  $('chat-name').textContent = model.name(number);
  $('chat-state').replaceChildren(h('span', { className: 'mono' }, model.label(number)),
    blocked ? ' · blocked' : isOutside(number) ? ' · outside line' : contact ? (model.online.has(number) ? ' · online' : ' · offline') : '');
  $('chat-call').hidden = inCall(number) || blocked;
  $('chat-call').title = call ? 'You are in a call with ' + model.short(call.number) : '';
  $('chat-call').disabled = !!call || !model.loggedIn || (isOutside(number) && !model.canDialOut());
  $('chat-close').hidden = !chat;
  $('chat-block').hidden = isOutside(number);
  $('chat-block-text').textContent = 'Block ' + them;
  $('chat-menu-box').hidden = blocked || (isOutside(number) && !chat);
  if ($('chat-menu-box').hidden) closeMenu();
  $('stranger').hidden = !!contact || !chat || blocked;
  $('stranger-block').hidden = isOutside(number);
  $('compose').hidden = closed === number || isOutside(number) || blocked;
  $('attach').hidden = !server.maxFile;
  $('text').placeholder = !wide.matches ? 'Message' : 'Message ' + them + (server.maxFile ? ' — or drop files here' : '');

  paintCall(number);

  const log = $('log');
  const items = chat ? chat.items : [];
  const now = JSON.stringify([number, closed, blocked, model.name(number), model.loggedIn, items.map((i) => [i.state, i.at, i.label, i.stage]), model.isTyping(number)]);
  paintProgress();
  if (now === drawn) return;
  const atEnd = log.scrollHeight - log.scrollTop - log.clientHeight < 60 || !drawn.startsWith('["' + number);
  drawn = now;
  log.replaceChildren(...paintItems(number, items));
  paintSide(number, items);
  paintProgress();
  if (atEnd || (items.length && items[items.length - 1].mine)) log.scrollTop = log.scrollHeight;
}

function paintItems(number, items) {
  if (model.blocked.has(number)) {
    return [h('div', { className: 'empty', role: 'status' }, h('b', {}, model.short(number) + ' is blocked'),
      'They cannot call you or send you anything, and have not been told. You can find them under Blocked people in Settings.', h('br'),
      h('button', { onclick: () => model.block(number, false).then(() => $('text').focus(), (e) => toast(e.message)) }, 'Unblock'))];
  }
  if (closed === number) {
    return [h('div', { className: 'empty', role: 'status' }, h('b', {}, 'Chat closed'),
      'The messages and call history were removed from this device.', h('br'),
      h('button', { className: 'primary', onclick: () => { closed = null; paint(); $('text').focus(); } }, 'Open new chat'))];
  }
  if (!items.length) {
    if (isOutside(number)) {
      return [h('p', { className: 'empty' }, 'Calls to this number go over your outside line and at your cost. They are encrypted as far as this server and no further.')];
    }
    return [h('p', { className: 'empty' }, 'Messages and call history exist only while this chat is open. ' +
      'Closing it removes them from this device.')];
  }
  const out = [];
  const lastDelivered = items.findLast((i) => i.mine && i.state === 'delivered');
  let before = '';
  for (const item of items) {
    if (day(item.at) !== before) {
      before = day(item.at);
      out.push(h('div', { className: 'day' }, before === day(Date.now()) ? 'Today' :
        new Date(item.at).toLocaleDateString([], { weekday: 'long', day: 'numeric', month: 'long' })));
    }
    out.push(paintItem(number, item, item === lastDelivered));
  }
  if (model.isTyping(number)) out.push(h('div', { className: 'typing' }, model.short(number) + ' is typing…'));
  return out;
}

// paintPiece is a piece of a message. A link is only a link: nothing is fetched
// for it until somebody opens it, and the other side is not told where from.
const paintPiece = ({ text, href }) => (href ? h('a', { href, target: '_blank', rel: 'noopener noreferrer' }, text) : text);

function paintItem(number, item, lastDelivered) {
  if (item.kind === 'call') {
    return h('div', { className: 'item call' + (item.missed ? ' missed' : '') }, h('div', {},
      h('div', { className: 'text' }, icon('call'), h('span', {}, item.label + ' · ' + time(item.at), item.lasted ? ' · ' + item.lasted : ''))));
  }
  let status = '';
  if (item.mine) {
    const them = model.short(number);
    if (item.state === 'failed') status = h('div', { className: 'status red' }, 'Not sent: ' + item.why);
    else if (item.state === 'waiting' || !model.loggedIn && item.state !== 'delivered') {
      status = h('div', { className: 'status' }, model.loggedIn ? 'Waiting until ' + them + ' is online' : 'Waiting for a connection');
    } else if (item.state === 'delivered' && lastDelivered) status = h('div', { className: 'status' }, 'Delivered');
  }
  return h('div', { className: 'item' + (item.mine ? ' mine' : '') }, h('span', { className: 'at' }, time(item.at)), h('div', { className: 'grow' },
    h('span', { className: 'by' }, item.mine ? 'You' : model.short(number)),
    item.kind === 'file' ? paintFile(number, item) : h('div', { className: 'text' }, ...links(item.text).map(paintPiece)),
    item.kind === 'file' && item.stage !== 'offered' ? '' : status));
}

// ---- files ----

function size(n) {
  for (const unit of ['bytes', 'kB', 'MB']) {
    if (n < 1000) return (unit === 'bytes' || n >= 100 ? Math.round(n) : n.toFixed(1)) + ' ' + unit;
    n /= 1000;
  }
  return n.toFixed(1) + ' GB';
}

// inUnit is how much of something has been done, in the unit the whole is in.
function inUnit(n, whole) {
  const [, unit] = size(whole).split(' ');
  n /= { bytes: 1, kB: 1e3, MB: 1e6, GB: 1e9 }[unit];
  return n < 10 && unit !== 'bytes' ? n.toFixed(1) : String(Math.round(n));
}

const still = (s) => (s < 100 ? Math.ceil(s) + ' s left' : s < 6000 ? Math.round(s / 60) + ' min left' : Math.round(s / 3600) + ' h left');

const moving = new Map(); // what shows how far a file is, so that only that is painted again

function kind(f) {
  const ext = ((/\.([a-z0-9]{1,4})$/i.exec(f.name) || [])[1] || 'file').toUpperCase();
  return h('span', { className: 'kind' + (ext === 'PDF' ? ' pdf' : ''), 'aria-hidden': 'true' }, ext);
}

// paintFile is a card among the bubbles.
function paintFile(number, f) {
  const them = model.short(number);
  const how = h('div', { className: 'how' }, size(f.size));
  const bar = h('progress', { max: 1, value: 0, 'aria-label': f.name });
  const foot = h('div', { className: 'foot' });
  const round = (name, label, onclick) => h('button', { type: 'button', className: 'act', 'aria-label': label, onclick }, icon(name));
  const cancel = () => round('cross', 'Cancel ' + f.name, () => model.cancelFile(number, f));
  const card = (...more) => h('div', { className: 'file ' + f.stage }, kind(f), h('div', { className: 'called' }, f.name), how, ...more);
  moving.delete(f);

  if (f.stage === 'moving') {
    moving.set(f, { how, bar, foot });
    return card(bar, foot, cancel());
  }
  if (f.stage === 'offered') {
    if (f.mine) {
      foot.textContent = f.state === 'delivered' ? 'Waiting until ' + them + ' accepts it' : 'Not offered yet';
      return card(foot, cancel());
    }
    return card(h('div', { className: 'acts' },
      h('button', { type: 'button', onclick: () => model.cancelFile(number, f) }, 'Decline'),
      h('button', { type: 'button', className: 'primary', onclick: () => model.acceptFile(number, f)
        .catch((e) => toast(e.message || 'This browser cannot receive files.')) }, 'Accept')));
  }
  const done = f.stage === 'done';
  const end = done ? (f.mine ? 'Sent' : 'Received') : f.stage === 'failed' ? (f.mine ? 'Not sent' : 'Not received') : 'Cancelled';
  how.append(' · ' + end);
  return card(f.blob ? round('save', 'Save ' + f.name + ' again', () => save(f)) : '');
}

const percent = (f) => (f.size ? Math.floor(100 * f.got / f.size) : 0) + '%';

function paintProgress() {
  for (const [f, { how, bar, foot }] of moving) {
    if (f.stage !== 'moving') {
      moving.delete(f);
      continue;
    }
    const took = (Date.now() - f.began) / 1000;
    const speed = took > 1 ? f.got / took : 0;
    const left = speed > 0 ? still((f.size - f.got) / speed) : '';
    bar.value = f.size ? f.got / f.size : 0;
    how.textContent = inUnit(f.got, f.size) + ' / ' + size(f.size) + (speed > 0 ? ' · ' + size(speed) + '/s' : '');
    foot.replaceChildren(
      h('span', {}, (f.mine ? 'Sending' : 'Receiving') + ' · ' + percent(f)), h('span', {}, left));
    const beside = besides.get(f);
    if (beside) beside.textContent = about(f);
  }
}

// ---- beside the chat, where there is room for it ----

const besides = new Map(); // the line about each file there

const when = (at) => (day(at) === day(Date.now()) ? 'Today' : new Date(at).toLocaleDateString([], { day: 'numeric', month: 'short' }));

function about(f) {
  if (f.stage === 'moving') return (f.mine ? 'Sending · ' : 'Receiving · ') + percent(f);
  return size(f.size) + ' · ' + {
    offered: f.mine ? 'waiting' : 'not accepted yet', done: when(f.at).toLowerCase(),
    failed: f.mine ? 'not sent' : 'not received', cancelled: 'cancelled',
  }[f.stage];
}

function paintSide(number, items) {
  const files = items.filter((i) => i.kind === 'file').reverse();
  const calls = items.filter((i) => i.kind === 'call').reverse();
  $('side-title').textContent = 'Files with ' + model.short(number);
  besides.clear();
  $('side-files').replaceChildren(...files.map((f) => {
    const line = h('small', {}, about(f));
    besides.set(f, line);
    return h('div', { className: 'row' }, kind(f), h('div', { className: 'grow' }, h('b', { title: f.name }, f.name), line));
  }), files.length ? '' : h('p', {}, 'No files in this chat.'));
  $('side-calls').replaceChildren(...calls.map((c) => h('div', {}, when(c.at) + ' ' + time(c.at) + ' · ',
    c.lasted ? h('span', { className: 'mono' }, c.lasted) : c.label)), calls.length ? '' : h('p', {}, 'No calls in this chat.'));
}
setInterval(paintProgress, 300);

// save hands a file to the browser, which puts it where downloads go.
function save(f) {
  const url = URL.createObjectURL(f.blob);
  h('a', { href: url, download: f.name }).click();
  setTimeout(() => URL.revokeObjectURL(url), 60000);
}

async function sendFiles(files) {
  const number = model.viewing;
  for (const file of files) {
    if (file.size > server.maxFile) {
      toast(file.name + ' is too large. This server passes on files of at most ' + size(server.maxFile) + '.');
      continue;
    }
    try {
      await model.sendFile(number, file);
    } catch (e) {
      toast('This browser cannot send files.');
      return;
    }
  }
}
$('attach').onclick = () => $('attached').click();
$('attached').onchange = () => {
  sendFiles([...$('attached').files]);
  $('attached').value = '';
};
const droppable = (e) => [...e.dataTransfer.types].includes('Files');
// Anywhere, or the browser leaves this page to open the file.
addEventListener('dragover', (e) => {
  if (!droppable(e)) return;
  e.preventDefault();
  $('chat').classList.toggle('drop', canDrop(e));
});
addEventListener('dragleave', (e) => { if (!e.relatedTarget) $('chat').classList.remove('drop'); });
addEventListener('drop', (e) => {
  if (!droppable(e)) return;
  e.preventDefault();
  $('chat').classList.remove('drop');
  if (canDrop(e)) sendFiles([...e.dataTransfer.files]);
});
const canDrop = (e) => view === 'chat' && !$('compose').hidden && !$('attach').hidden && $('chat').contains(e.target);

function paintCall(number) {
  const call = model.call;
  $('call-bar').hidden = !inCall(number);
  if (!inCall(number)) return;
  const them = model.short(call.number);
  const up = call.state === 'up';
  const incoming = call.state === 'incoming';
  const delay = isOutside(call.number) ? null : audio.delay();
  $('call-title').textContent = callTitle();
  $('call-time').textContent = up ? clock(Date.now() - call.since) : '';
  $('call-text').textContent = !model.loggedIn ? 'Reconnecting…' :
    incoming ? them + ' is calling' + (isOutside(call.number) ? ' on your outside line' : '') : !up ? 'Waiting for ' + them + ' to answer' :
      !audio.up ? 'There is no sound yet' : call.muted ? 'You are muted' :
        (poor ? 'Poor connection' : isOutside(call.number) ? 'Outside line' : 'HD audio') + (delay === null ? '' : ' · ' + delay + ' ms');
  $('call-text').title = up && delay !== null ? 'You hear what was said about ' + delay + ' ms ago.' : '';
  $('call-keys').hidden = !up || !isOutside(call.number);
  $('call-mute').hidden = !up || !audio.up;
  $('call-mute').setAttribute('aria-pressed', String(call.muted));
  $('call-mute').querySelector('use').setAttribute('href', call.muted ? '#i-mic-off' : '#i-mic');
  $('call-people').hidden = !up;
  $('call-them-name').textContent = them;
  paintTalking();
  $('call-speaker').hidden = !up || speakers < 2;
  $('call-sound').hidden = !up || audio.up || !!audio.starting;
  $('call-decline').hidden = $('call-answer').hidden = !incoming;
  $('call-end').hidden = incoming;
  $('call-end').title = up ? 'End call' : 'Stop calling';
  $('call-end').setAttribute('aria-label', $('call-end').title);
}

// paintTag shows on the name of somebody in the call what they are doing.
function paintTag(tag, name, state) {
  if (tag.dataset.state === state && tag.dataset.name === name) return;
  tag.dataset.state = state;
  tag.dataset.name = name;
  tag.setAttribute('aria-label', name + (state === 'quiet' ? '' : ', ' + state));
}

// paintTalking shows who is talking, for as long as the call is there to be seen.
let painting = 0;
function paintTalking() {
  cancelAnimationFrame(painting);
  const talking = audio.talking();
  paintTag($('call-me'), 'You', model.call && model.call.muted ? 'muted' : talking.me ? 'talking' : 'quiet');
  paintTag($('call-them'), $('call-them-name').textContent, model.call && model.call.themMuted ? 'muted' : talking.them ? 'talking' : 'quiet');
  if (audio.up && $('call-mute').offsetParent) painting = requestAnimationFrame(paintTalking);
}

let poor = false;
let speakers = 0;
setInterval(() => { if (model.call && view === 'chat' && screen === 'main') paintCall(model.viewing); }, 500);
setInterval(() => {
  if (!audio.up) return;
  poor = audio.poor();
  audio.outputs().then((all) => { speakers = all.length; }, () => {});
}, 5000);

async function dial(number) {
  if (model.call) return;
  if (!canCall()) {
    toast('This browser cannot make calls.');
    return;
  }
  try {
    // First the microphone, so that nobody is called who then hears nothing.
    await audio.start();
    if (model.call) return; // somebody was faster, and called us
    speakers = (await audio.outputs()).length;
    await model.dial(number);
  } catch (e) {
    if (!model.call) audio.stop();
    toast(e.message);
  }
  paint();
}

async function answer() {
  const call = model.call;
  try {
    await audio.start();
    speakers = (await audio.outputs()).length;
    if (model.call === call) {
      open(call.number);
      await model.answer();
    }
  } catch (e) {
    if (model.call === call) toast(e.message);
  }
  paint();
}

let busyUntil = 0;
let lastCall = null;

function sounds() {
  const call = model.call;
  if (lastCall && !call && lastCall.state !== 'incoming' ) {
    const chat = model.chats.get(lastCall.number);
    const item = chat && chat.items[chat.items.length - 1];
    // A moment of busy tone says that it was the other side.
    if (item && /^(Busy|Call declined|No answer|Call failed)/.test(item.label)) {
      busyUntil = Date.now() + 3000;
      setTimeout(sounds, 3050);
    }
  }
  const rang = !!lastCall && lastCall.state === 'incoming' && lastCall !== call;
  lastCall = call;
  const incoming = !!call && call.state === 'incoming';
  // For the desktop app, which rings as well when its window is put away.
  const { dataset } = document.body;
  if (incoming) {
    const name = model.name(call.number);
    const number = model.label(call.number);
    dataset.ringing = name === number ? number : name + ' (' + number + ')';
    dataset.ringingOn = isOutside(call.number) ? 'Outside line' : '';
  } else {
    delete dataset.ringing;
    delete dataset.ringingOn;
  }
  ringer.play(incoming ? 'incoming' : call && call.state === 'ringing' && !call.early ? 'ringback' :
    !call && Date.now() < busyUntil ? 'busy' : null);
  if (rang || (call && call.state === 'up' && !call.hushed)) {
    if (call) call.hushed = true;
    push.hush('call').catch(() => {});
  }

  let unread = 0;
  for (const chat of model.chats.values()) unread += chat.unread;
  document.title = incoming ? '☎ ' + model.name(call.number) + ' is calling' : (unread ? '(' + unread + ') ' : '') + 'websip';
}

$('chat-back').onclick = () => go('contacts');
$('chat-call').onclick = () => dial(model.viewing);
$('call-answer').onclick = () => busy($('call-answer'), answer);
$('call-decline').onclick = $('call-end').onclick = () => model.hangUp();
$('call-sound').onclick = () => audio.start().catch((e) => toast(e.message)).then(paint);
$('call-mute').onclick = () => {
  if (!model.call) return;
  audio.muted = !model.call.muted;
  model.mute(audio.muted);
};
$('call-keys').onclick = () => {
  const typed = h('div', { className: 'dialled number', role: 'status' });
  ask({
    title: 'Keypad', text: '',
    body: [typed, h('div', { className: 'keys' }, ...'123456789*0#'.split('').map((k) => h('button', {
      type: 'button', onclick: () => { model.digits(k); typed.textContent = (typed.textContent + k).slice(-16); },
    }, k)))],
    buttons: [['Close', '']],
  });
};
$('call-speaker').onclick = async () => {
  const outputs = await audio.outputs();
  const chosen = audio.sink || 'default';
  ask({
    title: 'Speaker', text: 'Where do you want to hear the call?',
    body: outputs.map((d, i) => h('button', {
      value: 'out', 'aria-pressed': String(d.deviceId === chosen),
      onclick: () => audio.setOutput(d.deviceId).catch((e) => toast(e.message)),
    }, d.label || 'Speaker ' + (i + 1))),
    buttons: [['Cancel', '']],
  });
};

// losses is what goes with a chat besides what was said.
function losses(number, ofCall) {
  const waiting = model.undelivered(number).filter((i) => i.kind === 'text').length;
  const files = model.busyFiles(number);
  return (files.length === 1 ? (files[0].mine ? ' Sending ' : ' Receiving ') + files[0].name + ' will be cancelled.' :
    files.length ? ' ' + files.length + ' files will be cancelled.' : '') +
    (waiting ? (waiting === 1 ? ' One message has' : ' ' + waiting + ' messages have') + ' not been delivered and will not be.' : '') +
    (model.call && model.call.number === number ?
      (model.call.state === 'incoming' ? ofCall : ' The call with ' + model.short(number) + ' will end.') : '');
}

// emptied is the box to type in going along with its chat.
function emptied(number) {
  drafts.delete(number);
  if (model.viewing !== number) return;
  $('text').value = '';
  grow();
}

$('chat-close').onclick = () => {
  const number = model.viewing;
  const chat = model.chats.get(number);
  if (!chat) return;
  const them = model.short(number);
  const received = model.files(number).some((f) => !f.mine && f.stage === 'done');
  const finish = () => {
    emptied(number);
    model.close(number);
    closed = number;
    paint();
  };
  if (!chat.items.length && !(model.call && model.call.number === number)) {
    finish();
    return;
  }
  ask({
    title: 'Close this chat?',
    text: 'The messages and call history are removed from this device and cannot be recovered. ' +
      (isOutside(number) ? '' : them + ' keeps their copy until they close the chat too.') +
      (received ? ' Files you received stay on your device, but are no longer listed here.' : '') +
      losses(number, ' The incoming call will be declined.'),
    buttons: [['Keep open', ''], ['Close chat', 'danger', finish]],
  });
};

const block = (number) => model.block(number).then(() => {
  emptied(number);
  if (closed === number) closed = null;
  paint();
});

function askToBlock(number) {
  ask({
    title: 'Block ' + model.name(number) + '?',
    text: model.short(number) + ' can no longer call you or send you messages and files. They are not told: to them you look offline.\n\n' +
      (model.chats.has(number) ? 'This also closes the chat and removes its messages and call history from this device.' +
        losses(number, ' The call stops ringing here.') + ' ' : '') +
      'You can unblock them in Settings.',
    buttons: [['Cancel', ''], ['Block', 'danger', () => block(number).catch((e) => toast(e.message))]],
  });
}
$('chat-block').onclick = $('stranger-block').onclick = () => askToBlock(model.viewing);

function grow() {
  const t = $('text');
  t.style.height = 'auto';
  const height = t.scrollHeight + 2; // the border
  t.style.height = Math.min(height, 132) + 'px';
  // Hidden until it is full, because scrollHeight is rounded and what is lost by
  // that would be something to scroll.
  t.style.overflowY = height > 132 ? 'auto' : 'hidden';
}
$('text').oninput = () => {
  grow();
  if ($('text').value) model.typing(model.viewing);
};
$('text').onkeydown = (e) => {
  // A phone's return key makes a new line, since the button is right there.
  if (e.key !== 'Enter' || e.shiftKey || e.isComposing || matchMedia('(pointer: coarse)').matches) return;
  e.preventDefault();
  $('compose').requestSubmit();
};
$('compose').onsubmit = (e) => {
  e.preventDefault();
  const wrong = model.send(model.viewing, $('text').value);
  if (wrong) {
    toast(wrong);
    return;
  }
  $('text').value = '';
  grow();
  $('text').focus();
};

// ---- contacts ----

$('stranger-add').onclick = () => model.saveContact(model.viewing, '');

$('chat-who').onclick = () => {
  const number = model.viewing;
  const contact = model.contact(number);
  const name = h('input', {
    value: contact ? contact.name : '', placeholder: 'Optional', maxLength: 64,
    autocomplete: 'off', 'aria-label': 'Name for this contact',
  });
  ask({
    title: model.label(number),
    text: contact ? 'The name is only for you.' : 'Add this person to your contacts. The name is only for you.',
    body: [name,
      contact ? h('button', { value: 'x', onclick: () => model.removeContact(number) }, 'Remove from contacts') : ''].filter(Boolean),
    buttons: [['Cancel', ''], [contact ? 'Save' : 'Add', 'primary', () => model.saveContact(number, name.value)]],
  });
};

// wrongPerson says why nobody can be looked up by what was typed, if that is so.
// A number will do as well, and so does a username of six digits: those are from
// before they were chosen.
function wrongPerson(who) {
  if (who === model.account.username || who === model.account.number) return 'That is you.';
  return validNumber(who) || /^\d{6}$/.test(who) ? '' : wrongUsername(who);
}

// find is whose number goes with what was typed.
async function find(who) {
  try {
    const number = await model.lookup(who);
    if (number === model.account.number) throw new Error('That is you.');
    return number;
  } catch (err) {
    throw err.code === 'number' ? new Error('There is nobody called ' + who + ' here.') : err;
  }
}

$('search').oninput = () => paintPeople();
$('add-toggle').onclick = () => {
  const on = $('quick-add').hidden;
  $('quick-add').hidden = !on;
  $('add-toggle').setAttribute('aria-expanded', String(on));
  if (on) $('quick-number').focus();
};
$('quick-add').onsubmit = (e) => {
  e.preventDefault();
  const who = typedUsername($('quick-number').value);
  const wrong = wrongPerson(who);
  if (wrong) {
    toast(wrong);
    return;
  }
  busy($('quick-add'), () => find(who).then((number) => {
    $('quick-number').value = '';
    $('add-toggle').click();
    if (!model.contact(number)) model.saveContact(number, '');
    open(number);
  }, (err) => toast(err.message)));
};

$('quick-out').onclick = () => {
  const number = outsideNumber($('quick-number').value);
  if (!validOutside(number)) {
    toast('Type the phone number to call.');
    return;
  }
  $('quick-number').value = '';
  $('add-toggle').click();
  open(outsideId(number));
  dial(outsideId(number));
};

let adding = ''; // the phone number, when it is one
let addOutside = false; // it is for the telephone network

function setAdding(digits) {
  adding = digits.slice(0, 32);
  paintAdding();
}

function paintAdding() {
  if (addOutside && !model.canDialOut()) addOutside = false;
  $('add-kind').hidden = !model.canDialOut();
  $('add-websip').setAttribute('aria-checked', String(!addOutside));
  $('add-outside').setAttribute('aria-checked', String(addOutside));
  $('add-title').textContent = addOutside ? 'Call a phone number' : 'Add a contact';
  $('add-text').textContent = addOutside ? 'This goes over your outside line. Your provider charges you for it.' :
    'Type their username. You see each other online once you have both added each other.';
  $('add-field').hidden = addOutside;
  $('add-dialled').hidden = $('add-keys').hidden = !addOutside;
  $('add-dialled').textContent = adding;
  $('add-save').textContent = addOutside ? 'Call' : 'Add contact';
  $('add-save').disabled = addOutside ? !validOutside(adding) : !!wrongPerson(typedUsername($('add-username').value));
}

function startAdding(outside) {
  addOutside = outside;
  $('add-username').value = '';
  problem('add', '');
  setAdding('');
  if (!outside) $('add-username').focus();
}

$('add-keys').append(...['1', '2', '3', '4', '5', '6', '7', '8', '9', '+', '0', '⌫'].map((k) => h('button', {
  type: 'button', className: k === '⌫' ? 'plain' : '', 'aria-label': k === '⌫' ? 'Delete digit' : k,
  onclick: () => setAdding(k === '⌫' ? adding.slice(0, -1) : adding + k),
}, k)));
$('add-websip').onclick = () => startAdding(false);
$('add-outside').onclick = () => startAdding(true);
$('add-open').onclick = () => { go('add'); startAdding(false); };
$('add-close').onclick = () => go('contacts');
$('add-username').oninput = () => {
  const who = typedUsername($('add-username').value);
  problem('add', who.length < 3 ? '' : wrongPerson(who));
  paintAdding();
};
$('add').onsubmit = (e) => {
  e.preventDefault();
  if (addOutside) {
    if (!validOutside(adding)) return;
    open(outsideId(adding));
    dial(outsideId(adding));
    return;
  }
  const who = typedUsername($('add-username').value);
  if (wrongPerson(who)) return;
  busy($('add-save'), () => find(who).then((number) => {
    if (!model.contact(number)) model.saveContact(number, '');
    open(number);
  }, (err) => problem('add', err.message)));
};
addEventListener('keydown', (e) => {
  if (view !== 'add' || screen !== 'main' || !addOutside || e.ctrlKey || e.metaKey) return;
  if (/^[\d+*#]$/.test(e.key)) setAdding(adding + e.key);
  if (e.key === 'Backspace') setAdding(adding.slice(0, -1));
});

// ---- settings ----

let cameFrom = null; // the chat to go back to

function openSettings() {
  cameFrom = model.viewing;
  $('set-name').value = '';
  problem('set-name', '');
  $('block-number').value = '';
  problem('block', '');
  unfolded = false;
  fillLine();
  go('settings');
}
function closeSettings() {
  if (cameFrom) open(cameFrom);
  else go('contacts');
}
$('open-settings').onclick = () => (inSettings() ? closeSettings() : openSettings());
$('settings-close').onclick = closeSettings;
$('tab-settings').onclick = openSettings;
$('tab-contacts').onclick = () => go('contacts');

function paintSettings() {
  const line = model.line;
  const [title, sub] = !line ? ['Add a SIP account', 'Call ordinary phone numbers through your own provider'] : {
    registering: ['Connecting…', line.address],
    registered: ['Connected', line.address],
    outbound: ['Ready for outgoing calls', line.address],
    failed: ['Not connected', lineProblem(line)[0]],
  }[line.state];
  $('line-link').hidden = !server.lines;
  $('line-disc').classList.toggle('good', model.canDialOut());
  $('line-title').textContent = title;
  $('line-sub').textContent = sub.replace(/^sip:/, '');
  $('set-number').textContent = model.account.username;
  $('set-email').textContent = model.account.email;
  $('name-save').hidden = !$('set-name').value.trim();
  paintDevices();
  const state = push.state();
  $('set-push-text').textContent = {
    on: 'You are told about calls and messages when this page is closed.',
    ask: 'Off. You only hear of calls and messages while this page is open.',
    denied: 'Blocked in the settings of your browser for this site.',
    unsupported: 'This browser does not have them.',
    failed: 'Allowed, but they could not be set up.',
  }[state];
  $('set-push').hidden = state === 'denied' || state === 'unsupported';
  $('set-push').textContent = { on: 'Test', ask: 'Turn on', failed: 'Try again' }[state] || '';
}

// ---- where the account is logged in ----

let devicesShown = '';

function paintDevices() {
  if (devicesShown === JSON.stringify(model.devices)) return;
  devicesShown = JSON.stringify(model.devices);
  $('devices').replaceChildren(...model.devices.map((d) => {
    const name = d.label || 'Unknown device';
    return h('div', { className: 'row' },
      h('span', { className: 'grow' }, name, h('small', {}, d.here ? 'This device' :
        'Last logged in on ' + new Date(d.seen).toLocaleDateString([], { day: 'numeric', month: 'long', timeZone: 'UTC' }))),
      h('button', { type: 'button', className: 'link', 'aria-label': 'Log out on ' + name, onclick: () => askToLogOut(d, name) }, 'Log out'));
  }));
}

function askToLogOut(d, name) {
  ask({
    title: d.here ? 'Log out here?' : 'Log out on ' + name + '?',
    text: d.here ? 'Your contacts and open chats are removed from this device. Your email address gets you back in.' :
      'A call on that device ends. It takes a code from your email address to log in there again.',
    buttons: [['Cancel', ''], ['Log out', 'danger', () => model.removeDevice(d).then(() => {
      if (!d.here) return;
      go('contacts');
      gone('You are logged out.');
    }, (err) => toast(err.message))]],
  });
}

// ---- another email address ----

let nextEmail = ''; // where the code went

// The two questions are asked in one dialog, the code once it has been sent.
function emailStep(address) {
  nextEmail = address;
  $('new-email-field').hidden = !!address;
  $('new-code-field').hidden = !address;
  $('email-text').textContent = address ? 'We sent a code of 6 letters to ' + address + '. It works for 15 minutes.' :
    'Your username stays the same. You need this address to log in on a new device, and nobody else sees it. We tell your old address that it was changed.';
  $('new-code').value = '';
  $('email-back').textContent = address ? 'Change address' : 'Cancel';
  $('email-next').textContent = address ? 'Confirm' : 'Send code';
  emailReady();
  $(address ? 'new-code' : 'new-email').focus();
}

function emailReady() {
  problem('new-email', '');
  $('email-next').disabled = nextEmail ? $('new-code').value.length !== 6 : !looksLikeEmail($('new-email').value);
}

$('open-email').onclick = () => {
  $('new-email').value = '';
  $('email-dialog').showModal();
  emailStep('');
};
$('new-email').oninput = emailReady;
$('new-code').oninput = () => {
  $('new-code').value = $('new-code').value.toUpperCase().replace(/[^A-Z]/g, '').slice(0, 6);
  emailReady();
};
$('email-back').onclick = () => (nextEmail ? emailStep('') : $('email-dialog').close());
$('change-email-form').onsubmit = (e) => {
  e.preventDefault();
  if ($('email-next').disabled) return;
  const address = $('new-email').value.trim();
  busy($('email-next'), async () => {
    try {
      if (!nextEmail) {
        await model.askCode(address);
        emailStep(address);
        return;
      }
      await model.changeEmail(nextEmail, $('new-code').value);
      $('email-dialog').close();
      toast('Your email address is changed.');
    } catch (err) {
      problem('new-email', err.code === 'mail' ? noMail : err.code === 'code' ? wrongCode(err.answer.left) :
        err.code === 'taken' ? 'That address has an account of its own.' : err.message);
    }
  });
};

// ---- blocked people ----

let unfolded = false; // whether a window shows them, under their row
let listed = '';

// They have a page of their own on a phone, and there is one list for both.
function placeBlocked() {
  $(wide.matches ? 'blocked-here' : 'blocked-page').append($('blocked'));
  $('line-more').open = wide.matches;
}
wide.addEventListener('change', () => {
  placeBlocked();
  if (view === 'blocked') unfolded = true;
  drawn = '';
  paint();
});
placeBlocked();

function paintBlocked() {
  $('blocked-count').textContent = model.blocked.size || 'None';
  $('blocked-here').hidden = !unfolded;
  if (wide.matches) $('open-blocked').setAttribute('aria-expanded', String(unfolded));
  else $('open-blocked').removeAttribute('aria-expanded');
  const all = [...model.blocked].map((n) => [n, model.name(n) === model.label(n) ? '' : model.name(n), model.label(n)]);
  if (listed === JSON.stringify(all)) return;
  listed = JSON.stringify(all);
  $('blocked-list').replaceChildren(...all.map(([n, name, label]) => h('div', { className: 'row' },
    h('span', { className: 'name' }, name || label), name ? h('span', { className: 'mono' }, label) : '',
    h('button', {
      type: 'button', className: 'link', 'aria-label': 'Unblock ' + (name || label),
      onclick: () => model.block(n, false).catch((e) => toast(e.message)),
    }, 'Unblock'))), all.length ? '' : h('div', { className: 'row dim', role: 'status' }, 'Nobody is blocked.'));
}

$('open-blocked').onclick = () => {
  if (wide.matches) unfolded = !unfolded;
  else view = 'blocked';
  paint();
};
$('blocked-back').onclick = () => go('settings');

const toBlock = () => typedUsername($('block-number').value);
$('block-number').oninput = () => {
  const who = toBlock();
  const wrong = wrongPerson(who);
  problem('block', who.length < 3 ? '' : wrong);
  $('block-add').disabled = !!wrong;
};
$('block-form').onsubmit = (e) => {
  e.preventDefault();
  const who = toBlock();
  if (wrongPerson(who)) return;
  const added = () => {
    $('block-number').value = '';
    $('block-add').disabled = true;
  };
  // With a chat there is something to lose, and that is asked first.
  busy($('block-add'), () => find(who).then((number) => {
    if (!model.chats.has(number)) return block(number).then(added);
    added();
    askToBlock(number);
  }).catch((err) => problem('block', err.message)));
};

// ---- the outside line ----

let changingLine = false;

// lineProblem is what went wrong and what the provider said about it.
function lineProblem(line) {
  const refused = /^40[137]\b|credentials/.test(line.detail || '');
  return [refused ? 'Your provider refused the login.' : 'The line does not work.',
    line.detail ? 'It said: ' + line.detail + '.' + (refused ? ' Enter the password again.' : '') : ''];
}

function fillLine() {
  const a = model.line ? model.line.account : { transport: 'udp', incoming: true };
  changingLine = false;
  $('line-server').value = a.server || '';
  $('line-user').value = a.user || '';
  $('line-login').value = a.login || '';
  $('line-port').value = a.port && a.port !== 5060 ? a.port : '';
  $(a.transport === 'tcp' ? 'line-tcp' : 'line-udp').checked = true;
  $('line-incoming').checked = a.incoming;
  $('line-password').value = '';
  problem('line', '');
}

function readLine() {
  const value = (id) => $('line-' + id).value.trim();
  return {
    server: value('server').replace(/^sip:/i, ''), user: value('user'), password: $('line-password').value, login: value('login'),
    port: value('port'), transport: $('line-tcp').checked ? 'tcp' : 'udp', incoming: $('line-incoming').checked,
  };
}

function paintLine() {
  $('line').hidden = !server.lines;
  if (!server.lines) {
    if (view === 'line') go('settings');
    return;
  }
  const line = model.line;
  const failed = !!line && line.state === 'failed';
  const form = !line || failed || changingLine;
  $('line-form').hidden = !form;
  $('line-there').hidden = form;
  $('line-change').hidden = form;
  $('line-remove').hidden = !line;
  $('line-acts').hidden = !line;
  $('line-failed').hidden = !failed;
  if (failed) [$('line-why').textContent, $('line-said').textContent] = lineProblem(line);
  $('line-password').classList.toggle('wrong', failed && !$('line-password').value);
  const f = readLine();
  $('line-connect').disabled = !(f.server && f.user && f.password) || !model.loggedIn;
  $('line-incoming-text').textContent = f.incoming ? 'Calls to your provider number ring here.' : 'Off. You can only call out on this line.';
  if (!line) return;
  $('line-address').textContent = line.address.replace(/^sip:/, '');
  $('line-state').textContent = { registering: 'Connecting…', registered: 'Connected', outbound: 'Ready' }[line.state] || '';
  $('line-state').classList.toggle('good', model.canDialOut());
  $('line-there-disc').classList.toggle('good', model.canDialOut());
  $('line-in').textContent = line.account.incoming ? 'Ring here like any other call, marked Outside line.' : 'Off. You can only call out on this line.';
}

$('open-line').onclick = () => { fillLine(); go('line'); };
$('line-back').onclick = () => go('settings');
$('line-change').onclick = () => { fillLine(); changingLine = true; paint(); $('line-password').focus(); };
$('line-form').oninput = () => { problem('line', ''); paintLine(); };
$('line-form').onsubmit = (e) => {
  e.preventDefault();
  if ($('line-connect').disabled) return;
  const f = readLine();
  // These would end up as another part of the address.
  if (/[\s<>;"@]/.test(f.server) || /[\s<>;"@:]/.test(f.user) || /[\s<>;"]/.test(f.login) || /\D/.test(f.port)) {
    problem('line', 'There is something in the server, the username, the login name or the port that does not belong there.');
    return;
  }
  busy($('line-connect'), async () => {
    $('line-connect').textContent = 'Connecting…';
    try {
      await model.setLine(f);
      changingLine = false;
      $('line-password').value = '';
    } catch (err) {
      problem('line', err.message.charAt(0).toUpperCase() + err.message.slice(1) + '.');
    }
    $('line-connect').textContent = 'Connect';
    paint();
  });
};
$('line-remove').onclick = () => ask({
  title: 'Remove the outside line?',
  text: 'You can no longer call phone numbers, and calls to your provider number no longer ring here.',
  buttons: [['Cancel', ''], ['Remove line', 'danger', () => model.removeLine().then(() => { fillLine(); go('settings'); }, (e) => toast(e.message))]],
});

function paintPush() {
  const state = push.state();
  $('push-banner').hidden = state !== 'ask' && state !== 'failed';
  $('push-text').textContent = 'Calls only ring while this page is open.';
}

async function turnOnPush() {
  try {
    if (push.state() === 'on') {
      const res = await fetch('/api/push/test', {
        method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ device: model.device }),
      });
      const { tried } = await res.json();
      const wrong = (tried || []).find((t) => t.error);
      toast(wrong ? wrong.service + ': ' + wrong.error : 'Sent. If nothing appears, look at the notification settings of your device.');
    } else await push.ask();
  } catch (e) {
    toast('Notifications could not be set up: ' + e.message);
  }
  paint();
}
$('push-on').onclick = $('set-push').onclick = turnOnPush;

$('set-name').oninput = () => {
  const name = typedUsername($('set-name').value);
  problem('set-name', name.length < 3 ? '' : wrongUsername(name));
  $('name-save').disabled = !!wrongUsername(name);
  paintSettings();
};
$('name-form').onsubmit = (e) => {
  e.preventDefault();
  const name = typedUsername($('set-name').value);
  if (wrongUsername(name)) return;
  busy($('name-save'), () => model.rename(name).then(() => {
    $('set-name').value = '';
    paintSettings();
    toast('You are called ' + name + ' now.');
  }, (err) => problem('set-name', err.message)));
};
$('set-delete').onclick = () => ask({
  title: 'Delete your account?',
  text: 'You lose the username ' + model.account.username + ', your contacts and your open chats. This cannot be undone.',
  buttons: [['Cancel', ''], ['Delete account', 'danger', () => model.deleteAccount().then(
    () => { go('contacts'); gone('Your account is deleted.'); }, (e) => toast(e.message))]],
});

// ---------------------------------------------------------------- dialogs --

// ask puts a question. Each button is its text, its class and what it does.
function ask({ title, text, body = [], buttons }) {
  const d = $('dialog');
  if (d.open) d.close();
  $('dialog-title').textContent = title;
  $('dialog-text').textContent = text;
  $('dialog-body').replaceChildren(...body);
  $('dialog-buttons').replaceChildren(...buttons.map(([label, className, act]) => h('button', {
    className, onclick: (e) => { e.preventDefault(); d.close(); if (act) act(); },
  }, label)));
  d.showModal();
}
// Enter in a field is the last button, which is the one that does something.
$('dialog-body').onkeydown = (e) => {
  if (e.key !== 'Enter' || e.target.tagName !== 'INPUT') return;
  e.preventDefault();
  $('dialog-buttons').lastChild.click();
};

let toastTimer = null;
function toast(text) {
  $('toast').textContent = text;
  $('toast').hidden = false;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => { $('toast').hidden = true; }, 5000);
}

// ---------------------------------------------------------------- the rest --

addEventListener('beforeunload', (e) => {
  const waiting = [...model.chats.keys()].some((n) => model.undelivered(n).length);
  const files = [...model.chats.keys()].some((n) => model.busyFiles(n).length);
  if (waiting || files || model.call) e.preventDefault();
});
addEventListener('online', () => connection.wake());
addEventListener('focus', seen);
document.addEventListener('visibilitychange', () => {
  if (document.visibilityState !== 'visible') return;
  connection.wake();
  seen();
});
function seen() {
  if (view === 'chat' && model.viewing && looking(model.viewing)) open(model.viewing);
}

// A phone locks its screen during a call, and with it the page.
let lock = null;
setInterval(() => {
  if (model.call && model.call.state === 'up' && navigator.wakeLock && !lock && document.visibilityState === 'visible') {
    lock = navigator.wakeLock.request('screen').then((l) => {
      l.onrelease = () => { lock = null; };
      return l;
    }, () => { lock = null; });
  } else if (!model.call && lock) {
    lock.then((l) => l && l.release());
  }
}, 1000);

wait('Connecting…');
push.register().catch((e) => console.warn('push:', e.message));
connection.start();
