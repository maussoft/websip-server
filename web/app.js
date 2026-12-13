// The page: it shows what the model knows and passes on what people do.

import { Connection } from './connection.js';
import {
  validNumber, validUsername, typedUsername, clock, links, isOutside, outsideId, outsideNumber, validOutside, size,
} from './model.js';
import { GroupModel, isGroup, and } from './groups.js';
import { MOST, LONGEST } from './lists.js';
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

const model = new GroupModel({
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
      hearGroup();
      if (event === 'people') return;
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

let view = 'contacts'; // or chat, settings, line and blocked
let closed = null; // the number whose chat was closed and is still on screen
let drawn = ''; // what the log shows now

// looking reports whether somebody sees the chat with number.
const looking = (number) => screen === 'main' && view === 'chat' && model.viewing === number &&
  document.visibilityState === 'visible' && document.hasFocus();

// alert is the model asking for attention. It returns whether it has it already.
function alert(number, kind, from) {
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
  const body = isGroup(number) ? model.name(from) + ' in a group' : model.name(number);
  if (!document.hasFocus()) {
    // The desktop app puts up a notification of its own, and then says so.
    const told = !dispatchEvent(new CustomEvent('websip-notice', { cancelable: true, detail: { title, body } }));
    if (!told) push.show(title, body, 'message-' + number).catch(() => {});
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
  if (view === 'chat' && isGroup(model.viewing) && !model.chats.has(model.viewing)) { // left on another device
    model.viewing = null;
    view = 'contacts';
  }
  $('main').dataset.view = view;
  $('chat').hidden = view !== 'chat';
  // In a window the settings are one page, and on a phone three.
  const settings = inSettings();
  $('settings').hidden = !settings;
  $('open-settings').setAttribute('aria-pressed', String(settings));
  $('nobody').hidden = view !== 'contacts';
  $('tab-contacts').setAttribute('aria-current', view === 'contacts' ? 'page' : 'false');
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
  sounds();
}

const inSettings = () => ['settings', 'line', 'blocked'].includes(view);

function paintPeople() {
  const byName = (a, b) => model.name(a).localeCompare(model.name(b));
  const there = (n) => !model.blocked.has(n); // those who are blocked are in the settings
  const chats = [...model.chats.values()].sort((a, b) => b.at - a.at).map((c) => c.number).filter(there);
  const rest = model.contacts.map((c) => c.number).filter((n) => !model.chats.has(n) && there(n)).sort(byName);
  const q = $('search').value.trim().toLowerCase();
  const wanted = (n) => !q || inCall(n) || matches(n, q);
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
  $('search-clear').hidden = !$('search').value;
  const more = offers();
  list.append(...more);
  if (!groups.length && !more.length && $('find-problem').hidden) {
    const me = model.account.username === typedUsername(q);
    list.append(h('p', { role: 'status' }, q ? (me ? 'That is you.' : 'No contacts found') :
      'Nobody here yet. Type somebody’s username above to add them, or give them yours.'));
    if (!q) {
      list.append(h('button', { className: 'give', onclick: () => $('my-menu').querySelector(navigator.share ? '[data-share]' : '[data-copy]').click() },
        navigator.share ? 'Share your username' : 'Copy your username'));
    }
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
const callTag = (number) => (inCall(number) ? { up: 'In call', incoming: 'Ringing' }[model.call.state] || 'Calling' :
  running(number) ? running(number).people.length + ' in call' : '');

// running is the call that goes on in a group, whether we are in it or not.
const running = (number) => {
  const chat = model.chats.get(number);
  return (chat && chat.running) || null;
};

function person(number) {
  const chat = model.chats.get(number);
  const name = model.name(number);
  const b = h('button', {
    className: 'person', onclick: () => { open(number); if (wide.matches) $('text').focus(); },
    'aria-current': String(view === 'chat' && model.viewing === number),
  },
  isOutside(number) ? icon('call') : isGroup(number) ? h('span', { className: 'group', role: 'img', 'aria-label': 'Group' }, icon('people')) : h('i', { className: 'dot' + (model.online.has(number) ? ' on' : '') }),
  h('span', { className: 'name' }, name),
  callTag(number) ? h('span', { className: 'calling' }, icon('call'), callTag(number)) : '',
  chat && chat.unread ? h('span', { className: 'count', role: 'img', 'aria-label': chat.unread + ' unread' }, String(chat.unread)) : '',
  name === model.label(number) || isGroup(number) && callTag(number) ? '' : h('span', { className: 'num' }, model.label(number)));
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
  const group = isGroup(number);
  const out = group && chat.out;
  if (group) {
    $('chat-state').textContent = out ? 'You are not in this group any more' : !model.others(number).length ? 'Only you are left' :
      model.label(number) + (chat.group.name ? ' · ' + model.people(number) : model.mine(number) ? ' · you started it' : '');
  } else {
    $('chat-state').replaceChildren(h('span', { className: 'mono' }, model.label(number)),
      blocked ? ' · blocked' : isOutside(number) ? ' · outside line' : contact ? (model.online.has(number) ? ' · online' : ' · offline') : '');
  }
  $('chat-who').title = group ? 'Who is in the group' : 'Contact details';
  $('chat-call').hidden = inCall(number) || blocked || out || !!running(number);
  $('chat-call').title = call ? 'You are in a call with ' + model.short(call.number) : '';
  $('chat-call').disabled = !!call || !model.loggedIn || (isOutside(number) && !model.canDialOut()) ||
    group && !model.others(number).length;
  $('chat-group').hidden = isOutside(number);
  $('chat-group-text').textContent = !group ? 'Start a group with ' + them : model.mine(number) ? 'Add or remove people' : 'New group with these people';
  $('chat-close-text').textContent = group && !out ? 'Close and leave' : 'Close chat';
  $('chat-close').hidden = !chat;
  $('chat-save').hidden = !chat || !chat.items.length;
  $('chat-block').hidden = isOutside(number) || group;
  $('chat-block-text').textContent = 'Block ' + them;
  $('chat-menu-box').hidden = blocked || (isOutside(number) && !chat);
  if ($('chat-menu-box').hidden) closeMenu();
  $('stranger').hidden = group || !!contact || !chat || blocked;
  $('stranger-block').hidden = isOutside(number);
  $('compose').hidden = closed === number || isOutside(number) || blocked || out;
  $('attach').hidden = !maxFile(number) || group && !model.others(number).length;
  $('text').placeholder = group ? 'Message the group' : !wide.matches ? 'Message' : 'Message ' + them + (maxFile(number) ? ' — or drop files here' : '');

  paintCall(number);

  const log = $('log');
  const items = chat ? chat.items : [];
  const now = JSON.stringify([number, closed, blocked, model.name(number), model.loggedIn, items.map((i) => [i.state, i.at, i.label, i.stage, i.to ? model.waitingFor(number, i) : 0,
    i.people ? [...i.people.values()].map((p) => [p.stage, i.got.has(p.number)]) : 0]),
    group ? [model.typists(number), chat.group.members.map((n) => model.name(n)), [...chat.left]] : model.isTyping(number)]);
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
    if (isGroup(number) && model.mine(number)) return [startedGroup()];
    if (isOutside(number)) {
      return [h('p', { className: 'empty' }, 'Calls to this number go over your outside line and at your cost. They are encrypted as far as this server and no further.')];
    }
    return [h('p', { className: 'empty' }, 'Messages and call history exist only while this chat is open. ' +
      (isGroup(number) ? 'Closing it takes you out of the group.' : 'Closing it removes them from this device.'))];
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
  if (isGroup(number)) {
    const who = model.typists(number).map((n) => model.short(n));
    if (who.length) out.push(h('div', { className: 'typing' }, who.length > 2 ? who.length + ' people are typing…' : and(who) + (who.length > 1 ? ' are' : ' is') + ' typing…'));
  } else if (model.isTyping(number)) out.push(h('div', { className: 'typing' }, model.short(number) + ' is typing…'));
  return out;
}

// paintPiece is a piece of a message. A link is only a link: nothing is fetched
// for it until somebody opens it, and the other side is not told where from.
const paintPiece = ({ text, href }) => (href ? h('a', { href, target: '_blank', rel: 'noopener noreferrer' }, text) : text);

function paintItem(number, item, lastDelivered) {
  if (item.kind === 'note') return h('div', { className: 'day note' }, item.text);
  if (item.kind === 'call') {
    return h('div', { className: 'item call' + (item.missed ? ' missed' : '') }, h('div', {},
      h('div', { className: 'text' }, icon('call'), h('span', {}, item.label + ' · ' + time(item.at), item.lasted ? ' · ' + item.lasted : ''))));
  }
  let status = '';
  if (item.mine) {
    const them = item.to ? and(model.waitingFor(number, item).map((n) => model.short(n))) : model.short(number);
    if (item.state === 'failed') status = h('div', { className: 'status red' }, 'Not sent: ' + item.why);
    else if (item.state === 'waiting' || !model.loggedIn && item.state !== 'delivered') {
      status = h('div', { className: 'status' }, !model.loggedIn ? 'Waiting for a connection' :
        item.to ? 'Waiting for ' + them : 'Waiting until ' + them + ' is online');
    } else if (item.state === 'delivered' && lastDelivered) status = h('div', { className: 'status' }, 'Delivered');
  }
  const from = !item.mine && item.from;
  return h('div', { className: 'item' + (item.mine ? ' mine' : '') + (from ? ' named c' + model.colour(number, from) % 7 : '') }, h('span', { className: 'at' }, time(item.at)), h('div', { className: 'grow' },
    h('span', { className: 'by' }, item.mine ? 'You' : model.short(from || number)),
    item.kind === 'file' ? paintFile(number, item) : h('div', { className: 'text' }, ...links(item.text).map(paintPiece)),
    item.kind === 'file' && item.stage !== 'offered' ? '' : status));
}

// ---- files ----

// inUnit is how much of something has been done, in the unit the whole is in.
function inUnit(n, whole) {
  const [, unit] = size(whole).split(' ');
  n /= { bytes: 1, kB: 1e3, MB: 1e6, GB: 1e9 }[unit];
  return n < 10 && unit !== 'bytes' ? n.toFixed(1) : String(Math.round(n));
}

const still = (s) => (s < 100 ? Math.ceil(s) + ' s left' : s < 6000 ? Math.round(s / 60) + ' min left' : Math.round(s / 3600) + ' h left');

// maxFile is the largest file that can be sent here.
const maxFile = (number) => (isGroup(number) ? server.maxGroupFile : server.maxFile) || 0;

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

  if (f.people) {
    const all = [...f.people.values()];
    how.append(' · ' + sentTo(f));
    return card(h('ul', { className: 'to' }, ...all.map((p) => {
      const line = h('span', {}, partly(number, f, p));
      if (p.stage === 'moving') moving.set(p, { line });
      return h('li', { className: p.stage }, h('b', {}, model.name(p.number)), line);
    })), f.stage === 'offered' ? cancel() : '');
  }
  if (f.stage === 'queued') {
    foot.textContent = 'Waiting for its turn. Others in the group go first.';
    return card(foot, cancel());
  }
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

// sentTo is how far a file for a group is, and partly how far it is for one of them.
const sentTo = (f) => 'sent to ' + [...f.people.values()].filter((p) => p.stage === 'done').length + ' of ' + f.people.size;

function partly(number, f, p) {
  switch (p.stage) {
    case 'offered': return f.got.has(p.number) ? 'not accepted yet' : 'not offered yet';
    case 'queued': return 'waiting for their turn';
    case 'moving': return p.carrier ? percent(p) : 'starting';
    case 'done': return 'has it';
    case 'failed': return 'not sent';
    default: return p.stopped || p.theirs || !model.others(number).includes(p.number) ? 'cancelled' : 'declined';
  }
}

const percent = (f) => (f.size ? Math.floor(100 * f.got / f.size) : 0) + '%';

function paintProgress() {
  for (const [f, { how, bar, foot, line }] of moving) {
    if (f.stage !== 'moving') {
      moving.delete(f);
      continue;
    }
    const took = (Date.now() - f.began) / 1000;
    const speed = took > 1 ? f.got / took : 0;
    const left = speed > 0 ? still((f.size - f.got) / speed) : '';
    if (line) { // of one person in a group
      line.textContent = f.carrier ? [percent(f), left].filter(Boolean).join(' · ') : 'starting';
      continue;
    }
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
  if (f.people) return size(f.size) + ' · ' + sentTo(f);
  if (f.stage === 'moving') return (f.mine ? 'Sending · ' : 'Receiving · ') + percent(f);
  return size(f.size) + ' · ' + {
    offered: f.mine ? 'waiting' : 'not accepted yet', queued: 'waiting', done: when(f.at).toLowerCase(),
    failed: f.mine ? 'not sent' : 'not received', cancelled: 'cancelled',
  }[f.stage];
}

function paintSide(number, items) {
  if (isGroup(number)) {
    const all = model.members(number);
    $('side-title').textContent = 'People — ' + all.length;
    const files = fileRows(items);
    $('side-files').replaceChildren(...all.map((n) => memberRow(number, n)), ...(files.length ? [h('h2', { className: 'over' }, 'Files'), ...files] : []));
  } else paintSideFiles(number, items);
  const calls = items.filter((i) => i.kind === 'call').reverse();
  $('side-calls').replaceChildren(...calls.map((c) => h('div', {}, when(c.at) + ' ' + time(c.at) + ' · ',
    c.lasted ? h('span', { className: 'mono' }, c.lasted) : c.label)), calls.length ? '' : h('p', {}, 'No calls in this chat.'));
}

function paintSideFiles(number, items) {
  const files = fileRows(items);
  $('side-title').textContent = 'Files with ' + model.short(number);
  $('side-files').replaceChildren(...files, files.length ? '' : h('p', {}, 'No files in this chat.'));
}

function fileRows(items) {
  besides.clear();
  return items.filter((i) => i.kind === 'file').reverse().map((f) => {
    const line = h('small', {}, about(f));
    besides.set(f, line);
    return h('div', { className: 'row' }, kind(f), h('div', { className: 'grow' }, h('b', { title: f.name }, f.name), line));
  });
}
setInterval(paintProgress, 300);

// save hands a file to the browser, which puts it where downloads go.
function save(f) {
  const url = URL.createObjectURL(f.blob);
  h('a', { href: url, download: f.name }).click();
  setTimeout(() => URL.revokeObjectURL(url), 60000);
}

function sendFiles(files) {
  const number = model.viewing;
  const most = maxFile(number);
  const fit = files.filter((f) => f.size <= most);
  const large = files.find((f) => f.size > most);
  if (large) toast(large.name + ' is too large. This server passes on files of at most ' + size(most) + (isGroup(number) ? ' to a group.' : '.'));
  if (!fit.length) return;
  if (isGroup(number)) {
    // Everybody gets it apart, one after the other, and that can take long.
    const people = model.others(number).length;
    const once = fit.reduce((sum, f) => sum + f.size, 0);
    // Files go side by side, so the largest one decides how long.
    const seconds = server.fileRate ? Math.max(...fit.map((f) => f.size)) * people * 8 / server.fileRate : 0;
    if (people > 1 && (seconds > 120 || once * people > 100e6)) {
      ask({
        title: fit.length === 1 ? 'Send ' + fit[0].name + '?' : 'Send ' + fit.length + ' files?',
        text: 'Each of the ' + people + ' others gets ' + (fit.length === 1 ? 'it' : 'them') + ' separately, one person after the other. If they all accept, you send ' +
          size(once * people) + (seconds ? ', which takes at least ' + lasting(seconds) : '') + '. Keep websip open until then.',
        buttons: [['Cancel', ''], ['Send', 'primary', () => { offerFiles(number, fit); }]],
      });
      return;
    }
  }
  offerFiles(number, fit);
}

const lasting = (seconds) => {
  const minutes = Math.ceil(seconds / 60);
  return minutes < 90 ? minutes + (minutes === 1 ? ' minute' : ' minutes') : Math.round(minutes / 60) + ' hours';
};

async function offerFiles(number, files) {
  for (const file of files) {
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
  const call = inCall(number) ? model.call : null;
  const there = running(number); // in a group
  $('call-bar').hidden = !call && !there;
  if (!call && !there) return;
  const them = model.short(number);
  const up = !!call && call.state === 'up';
  const incoming = !!call && call.state === 'incoming';
  const delay = !call || isOutside(number) ? null : audio.delay();
  const people = there ? there.people.map((p) => p.number) : [];
  const me = model.account.number;
  if (call && call.group) hearGroup();

  $('call-title').textContent = !call ? 'Group call' : callTitle();
  const since = up ? call.since : !call && there.since;
  $('call-time').textContent = since ? clock(Date.now() - since) : '';
  $('call-text').textContent = !model.loggedIn ? 'Reconnecting…' :
    !call ? and(people.map((n) => model.who(n))) + (people.length > 1 || people[0] === me ? ' are' : ' is') + ' in it' :
      incoming ? (call.group ? model.short(call.from) : them) + ' is calling' + (isOutside(number) ? ' on your outside line' : '') :
        !up ? (call.group ? 'Waiting for somebody to join' : 'Waiting for ' + them + ' to answer') :
          !audio.up ? 'There is no sound yet' : call.muted ? 'You are muted' :
            (poor ? 'Poor connection' : isOutside(number) ? 'Outside line' : call.group ? people.length + ' people · HD audio' : 'HD audio') + (delay === null ? '' : ' · ' + delay + ' ms');
  $('call-text').title = up && delay !== null ? 'You hear what was said about ' + delay + ' ms ago.' : '';
  $('call-keys').hidden = !up || !isOutside(number);
  $('call-mute').hidden = !up || !audio.up;
  if (call) {
    $('call-mute').setAttribute('aria-pressed', String(call.muted));
    $('call-mute').querySelector('use').setAttribute('href', call.muted ? '#i-mic-off' : '#i-mic');
  }
  $('call-people').hidden = !up && !there || incoming && people.length < 2;
  paintTalking();

  const note = there ? noteOfCall(number, call, there) : '';
  $('call-note').hidden = !note;
  $('call-note').textContent = note;
  $('call-speaker').hidden = !up || speakers < 2;
  $('call-sound').hidden = !up || audio.up || !!audio.starting;
  $('call-decline').hidden = !incoming;
  $('call-answer').hidden = call ? !incoming : !!model.call || people.includes(me);
  $('call-answer').textContent = call && !call.group ? 'Answer' : 'Join';
  $('call-end').hidden = !call || incoming;
  $('call-end').title = !up ? 'Stop calling' : call.group ? 'Leave call' : 'End call';
  $('call-end').setAttribute('aria-label', $('call-end').title);
}

// noteOfCall is who is not in a group call, and why we cannot be.
function noteOfCall(number, call, there) {
  if (!call) {
    if (there.people.some((p) => p.number === model.account.number)) return 'You are in it on another device.';
    return model.call ? 'You can join after your call with ' + model.short(model.call.number) + '.' : '';
  }
  const names = (all) => and(all.filter((n) => n !== model.account.number).map((n) => model.short(n)));
  const ringing = names(there.ringing);
  if (ringing) return (call.state === 'up' ? 'Still ringing: ' : call.state === 'incoming' ? 'Also ringing: ' : 'Ringing: ') + ringing;
  const absent = names(model.others(number).filter((n) => !there.people.some((p) => p.number === n)));
  return call.state === 'up' && absent ? 'Not in the call: ' + absent : '';
}

// hearGroup tells the audio whose voices there are.
function hearGroup() {
  if (model.call && model.call.group) audio.group(model.voices().map((p) => p.slot));
}

// tags is who to show in the call, and what they are doing.
function tags() {
  const { call } = model;
  const number = model.viewing;
  const talking = audio.talking();
  const doing = (muted, speaks) => (muted ? 'muted' : speaks ? 'talking' : 'quiet');
  const there = running(number);
  const mine = inCall(number);
  const us = { key: 'me', name: 'You', state: doing(mine && call.muted, mine && talking.me) };
  if (there) {
    const me = model.account.number;
    const others = there.people.filter((p) => p.number !== me)
      .map((p) => ({ key: p.number, name: model.short(p.number), state: doing(p.muted, mine && talking.slots.has(p.slot)) }));
    return there.people.length > others.length ? [us, ...others] : others;
  }
  return mine ? [us, { key: 'them', name: model.short(number), state: doing(call.themMuted, talking.them) }] : [];
}

// paintTag shows on the name of somebody in the call what they are doing.
function paintTag(tag, { name, state }) {
  if (tag.dataset.state === state && tag.dataset.name === name) return;
  tag.dataset.state = state;
  tag.dataset.name = name;
  tag.lastElementChild.textContent = name;
  tag.setAttribute('aria-label', name + (state === 'quiet' ? '' : ', ' + state));
}

// paintTalking shows who is talking, for as long as the call is there to be seen.
let painting = 0;
function paintTalking() {
  cancelAnimationFrame(painting);
  const box = $('call-people');
  const all = tags();
  if ([...box.children].map((t) => t.dataset.key).join() !== all.map((t) => t.key).join()) {
    box.replaceChildren(...all.map(({ key }) => {
      const tag = $('tag').content.firstElementChild.cloneNode(true);
      tag.dataset.key = key;
      return tag;
    }));
  }
  all.forEach((t, i) => paintTag(box.children[i], t));
  if (audio.up && box.offsetParent) painting = requestAnimationFrame(paintTalking);
}

let poor = false;
let speakers = 0;
setInterval(() => { if ((model.call || running(model.viewing)) && view === 'chat' && screen === 'main') paintCall(model.viewing); }, 500);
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
    const name = model.name(call.from || call.number);
    const number = call.group ? model.name(call.number) : model.label(call.number);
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
  document.title = incoming ? '☎ ' + model.name(call.from || call.number) + ' is calling' : (unread ? '(' + unread + ') ' : '') + 'websip';
}

$('chat-back').onclick = () => go('contacts');
$('chat-call').onclick = () => dial(model.viewing);
$('call-answer').onclick = () => busy($('call-answer'), () => (model.call ? answer() : dial(model.viewing)));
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
      (model.call.state === 'incoming' ? ofCall : isGroup(number) ? ' You leave the call as well.' : ' The call with ' + model.short(number) + ' will end.') : '');
}

// emptied is the box to type in going along with its chat.
function emptied(number) {
  drafts.delete(number);
  if (model.viewing !== number) return;
  $('text').value = '';
  grow();
}

$('chat-save').onclick = () => {
  const { name, text } = model.transcript(model.viewing);
  save({ name, blob: new Blob([text], { type: 'text/plain;charset=utf-8' }) });
};

$('chat-close').onclick = () => {
  const number = model.viewing;
  const chat = model.chats.get(number);
  if (!chat) return;
  const them = model.short(number);
  const received = model.files(number).some((f) => !f.mine && f.stage === 'done');
  const finish = () => {
    emptied(number);
    model.close(number);
    if (!isGroup(number)) closed = number;
    paint();
  };
  if (!chat.items.length && !(model.call && model.call.number === number) && !(isGroup(number) && chat.told)) {
    finish();
    return;
  }
  if (isGroup(number)) {
    ask({
      title: chat.out ? 'Close this chat?' : 'Leave this group?',
      text: (chat.out ? '' : 'Closing this chat takes you out of the group. The others are told, and stop sending to you.' +
        (model.mine(number) ? ' You started this group: once you are gone, nobody can be added or removed, and the name stays as it is.' : '') + '\n\n') +
        'The messages and call history are removed from this device and cannot be recovered. The others keep their copy until they close the chat too.' +
        losses(number, ' The incoming call will be declined.'),
      buttons: [['Stay', ''], [chat.out ? 'Close chat' : 'Close and leave', 'danger', finish]],
    });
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
  if (isGroup(number)) {
    showGroup(number);
    return;
  }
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
// Only a username will do: digits are a phone number, and for the outside line.
function wrongPerson(who) {
  return who === model.account.username ? 'That is you.' : wrongUsername(who);
}

// find is whose number goes with what was typed.
async function find(who) {
  try {
    const number = await model.lookup(who);
    if (number === model.account.number) throw new Error('That is you.');
    return number;
  } catch (err) {
    if (err.code !== 'number') throw err;
    throw Object.assign(new Error('There is nobody called ' + who + ' here.'), { nobody: true });
  }
}

// The search above the contacts also finds who is not one yet. Nobody is looked
// up while typing, only when asked to.
$('search').oninput = () => {
  missing = '';
  problem('find', '');
  paintPeople();
};
$('search').onkeydown = (e) => {
  if (e.key !== 'Enter' || e.isComposing) return;
  e.preventDefault();
  // Never a phone number: that is at somebody's cost, and has its own button.
  const q = $('search').value.trim().toLowerCase();
  if (!q) return;
  const found = [...$('people').querySelectorAll('.person')].map((b) => b.dataset.number).filter((n) => matches(n, q));
  const number = found.find((n) => model.label(n).toLowerCase() === q) || found[0];
  if (number) openFound(number);
  else if (toAdd()) addTyped();
};
$('search-clear').onclick = () => {
  clearSearch();
  $('search').focus();
};

function clearSearch() {
  $('search').value = missing = '';
  problem('find', '');
  paintPeople();
}

function openFound(number) {
  clearSearch();
  open(number);
  if (wide.matches) $('text').focus();
}

// matches reports whether number is one that q looks for, which is in lower case.
function matches(number, q) {
  if (isGroup(number)) {
    return [model.name(number), ...model.others(number).flatMap((n) => [model.name(n), model.label(n)])].some((s) => s.toLowerCase().includes(q));
  }
  const label = model.label(number).toLowerCase();
  return model.name(number).toLowerCase().includes(q) || label.includes(q) ||
    isOutside(number) && validOutside(outsideNumber(q)) && label.includes(outsideNumber(q));
}

// known is everybody who can be in the list.
const known = () => [...model.chats.keys(), ...model.contacts.map((c) => c.number)].filter((n) => !model.blocked.has(n));

// toAdd is the username in the search, if it can be of somebody who is not in
// the list. With a space in it, it is a name.
function toAdd() {
  const typed = $('search').value.trim();
  const who = typedUsername(typed);
  if (!who || /\s/.test(typed) || wrongPerson(who)) return '';
  return known().some((n) => n === who || model.label(n) === who) ? '' : who;
}

// toDial is the phone number in the search. Digits are always one, with or
// without a + before them, and never the number of an account.
function toDial() {
  const number = outsideNumber($('search').value);
  return server.lines && validOutside(number) && !known().includes(outsideId(number)) ? number : '';
}

let finding = ''; // the username that is being looked up
let missing = ''; // the one that nobody has

async function addTyped() {
  const who = toAdd();
  if (!who || finding) return;
  finding = who;
  problem('find', '');
  paintPeople();
  let number, wrong;
  try {
    number = await find(who);
  } catch (err) {
    wrong = err.message;
    if (err.nobody) missing = who;
  }
  finding = '';
  // What was typed since then is about somebody else.
  if (toAdd() !== who) {
    paintPeople();
    return;
  }
  if (wrong) {
    problem('find', wrong);
    paintPeople();
    return;
  }
  if (!model.contact(number)) model.saveContact(number, '');
  openFound(number);
}

// offers are the rows under the contacts that were found: to add somebody, and
// to call a phone number.
function offers() {
  const row = (key, label, name, act, hint) => {
    const b = h('button', { className: 'person offer ' + key, onclick: act },
      icon(key === 'call' ? 'call' : 'plus'), h('span', { className: 'name' }, label + ' ', h('b', { className: 'mono' }, name)));
    b.dataset.number = key;
    return [h('h3', { className: 'over' }, key === 'call' ? 'Outside line' : 'Not in your contacts'), b, h('p', {}, hint)];
  };
  const who = toAdd() === missing ? '' : toAdd();
  const number = toDial();
  const rows = [];
  if (who) {
    rows.push(...row('add', finding === who ? 'Looking for' : 'Add', who, addTyped,
      'You see each other online once you have both added each other.'));
  }
  if (number && !model.canDialOut()) {
    rows.push(...row('call', model.line ? 'Check your outside line to call' : 'Set up an outside line to call', $('search').value.trim(), $('open-line').onclick,
      model.line ? 'Your outside line is not connected now.' : 'This is a phone number. You can call those with a SIP account from a phone provider.'));
  } else if (number) {
    rows.push(...row('call', 'Call', $('search').value.trim(), () => {
      clearSearch();
      open(outsideId(number));
      dial(outsideId(number));
    }, 'This goes over your outside line. Your provider charges you for it.'));
  }
  return rows;
}

// ---- groups ----

// startedGroup is what there is to know about a group that is empty yet.
function startedGroup() {
  const fact = (name, text) => h('p', {}, icon(name), h('span', {}, text));
  return h('div', { className: 'started' }, h('b', {}, 'You started a group'),
    fact('send', 'The others do not know about it until you write or call.'),
    fact('group', 'Only you can add or remove people and change the name, until you close or reload this page.'),
    fact('bin', 'Messages exist only while this chat is open. Closing it takes you out of the group.'));
}

// memberRow is somebody in a group, in a list of who is.
function memberRow(key, number) {
  const me = number === model.account.number;
  const { group, sure } = model.chats.get(key);
  const about = [
    number === group.owner && sure && 'started it',
    model.blocked.has(number) && 'blocked by you',
  ].filter(Boolean).join(', ');
  return h('div', { className: 'row member' }, h('div', { className: 'grow' }, h('b', {}, me ? 'You' : model.name(number)), about ? h('small', {}, about) : ''),
    h('span', { className: 'mono dim' }, me ? model.account.username : model.label(number)));
}

// showGroup says who is in a group, and has its name for whoever can change it.
function showGroup(key) {
  const { group, out } = model.chats.get(key);
  const mine = model.mine(key) && !out;
  const name = h('input', {
    value: group.name || '', placeholder: model.people(key), maxLength: LONGEST, autocomplete: 'off', 'aria-label': 'Name of the group',
  });
  ask({
    title: mine ? 'Name of the group' : model.name(key),
    text: mine ? 'Everybody in the group sees this name. Without one, the group is shown as the people in it.' : '',
    body: [...(mine ? [name] : []), h('div', { className: 'members' }, ...model.members(key).map((n) => memberRow(key, n)))],
    buttons: mine ? [['Cancel', ''], ['Save', 'primary', () => model.change(key, { name: name.value }).catch((e) => toast(e.message))]] : [['Close', '']],
  });
}

// The same screen starts a group and changes who is in one.
let picking = null; // the group that is changed, if any, and who was chosen

function pick(key, chosen) {
  picking = { key, chosen };
  const group = key && model.chats.get(key).group;
  $('group-title').textContent = key ? 'Add or remove people' : 'New group';
  $('group-save').textContent = key ? 'Save' : 'Start group';
  $('group-name').value = (group && group.name) || '';
  $('group-search').value = '';
  problem('group', '');
  paintPick();
  $('group-dialog').showModal();
  if (wide.matches) $('group-search').focus();
}

const roomLeft = () => picking.chosen.length < MOST - 1;
const enough = () => picking.chosen.length >= (picking.key ? 1 : 2);

function choose(number) {
  const on = picking.chosen.includes(number);
  if (!on && !roomLeft()) return;
  picking.chosen = on ? picking.chosen.filter((n) => n !== number) : [...picking.chosen, number];
  $('group-search').value = '';
  problem('group', '');
  paintPick();
}

function paintPick() {
  const { chosen } = picking;
  const n = chosen.length;
  $('group-count').textContent = !n ? (picking.key ? 'Choose who to add' : 'Choose 2 to ' + (MOST - 1) + ' people') : !enough() ? '1 chosen, choose at least one more' :
    n + ' chosen, ' + (roomLeft() ? 'up to ' + (MOST - 1) : 'the group is full');
  $('group-full').hidden = roomLeft();
  $('group-save').disabled = !enough();
  $('group-name').placeholder = n ? (n < 4 ? and(chosen.map((c) => model.short(c))) : model.short(chosen[0]) + ', ' + model.short(chosen[1]) + ' and ' + (n - 2) + ' others') : 'Such as Friday lunch';
  $('group-chips').hidden = !n;
  $('group-chips').replaceChildren(...chosen.map((c) => h('button', {
    type: 'button', 'aria-label': 'Take out ' + model.name(c), title: 'Take out ' + model.name(c), onclick: () => { choose(c); $('group-search').focus(); },
  }, h('span', {}, model.short(c)), icon('cross'))));

  const q = $('group-search').value.trim().toLowerCase();
  const all = model.contacts.map((c) => c.number).filter((c) => validNumber(c) && !model.blocked.has(c) && (!q || matches(c, q)))
    .sort((a, b) => model.name(a).localeCompare(model.name(b)));
  const row = (c) => {
    const on = chosen.includes(c);
    const b = h('button', {
      type: 'button', className: 'person pickable', role: 'checkbox', 'aria-checked': String(on), disabled: !on && !roomLeft(), onclick: () => choose(c),
    }, h('span', { className: 'box' }, on ? icon('tick') : ''), h('span', { className: 'name' }, model.name(c)),
    model.name(c) === model.label(c) ? '' : h('span', { className: 'num' }, model.label(c)));
    b.dataset.number = c;
    return b;
  };
  const list = $('group-people');
  const focused = list.contains(document.activeElement) ? document.activeElement.dataset.number : null;
  const scroll = list.scrollTop;
  const who = pickTyped();
  const groups = [['Online', all.filter((c) => model.online.has(c))], ['Offline', all.filter((c) => !model.online.has(c))]].filter(([, some]) => some.length);
  list.replaceChildren(...groups.flatMap(([label, some]) => [h('h3', { className: 'over' }, label), ...some.map(row)]),
    ...(who && $('group-problem').hidden ? [h('h3', { className: 'over' }, 'Not in your contacts'), h('button', { type: 'button', className: 'person offer add', onclick: addPicked },
      icon('plus'), h('span', { className: 'name' }, 'Add ', h('b', { className: 'mono' }, who)))] : []));
  if (!list.children.length && $('group-problem').hidden) {
    list.append(h('p', { role: 'status' }, q ? 'No contacts found' : 'You have no contacts yet. Type somebody’s username above to add them.'));
  }
  list.scrollTop = scroll;
  const again = focused && list.querySelector('[data-number="' + focused + '"]');
  if (again) again.focus();
}

// pickTyped is the username that was typed, if it can be of somebody else than
// those who are to be seen already.
function pickTyped() {
  const typed = $('group-search').value.trim();
  const who = typedUsername(typed);
  if (!who || !roomLeft() || /\s/.test(typed) || wrongPerson(who)) return '';
  return [...picking.chosen, ...model.contacts.map((c) => c.number)].some((c) => c === who || model.label(c) === who) ? '' : who;
}

async function addPicked() {
  const who = pickTyped();
  const now = picking;
  if (!who) return;
  try {
    const number = await find(who);
    if (picking !== now || pickTyped() !== who) return;
    if (model.blocked.has(number)) throw new Error('You have blocked ' + who + '.');
    if (!picking.chosen.includes(number)) choose(number);
  } catch (e) {
    if (picking !== now || pickTyped() !== who) return;
    problem('group', e.message);
    paintPick();
  }
}

$('group-search').oninput = () => {
  problem('group', '');
  paintPick();
};
$('group-search').onkeydown = (e) => {
  if (e.key !== 'Enter' || e.isComposing) return;
  e.preventDefault(); // it is not for starting the group
  const first = $('group-people').querySelector('.pickable:not(:disabled)');
  if ($('group-search').value.trim() && first) choose(first.dataset.number);
  else addPicked();
};
$('group-cancel').onclick = () => $('group-dialog').close();
$('group-form').onsubmit = (e) => {
  e.preventDefault();
  if (!enough()) return;
  const { key, chosen } = picking;
  const name = $('group-name').value;
  busy($('group-save'), async () => {
    try {
      if (key) await model.change(key, { others: chosen, name });
      else open(await model.start(chosen, name));
      $('group-dialog').close();
      if (wide.matches) $('text').focus();
    } catch (err) {
      problem('group', err.message);
    }
  });
};
$('group-new').onclick = () => pick(null, []);
$('chat-group').onclick = () => {
  const number = model.viewing;
  if (!isGroup(number)) pick(null, [number]);
  else pick(model.mine(number) ? number : null, model.others(number));
};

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
  // Without this page nobody can change the group any more.
  const groups = model.groups().some((c) => c.keys && c.told && model.others(c.number).length);
  if (waiting || files || groups || model.call) e.preventDefault();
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
