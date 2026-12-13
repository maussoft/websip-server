// The messenger without a page: its model and its connection, against a server
// that says what the test has it say.
import assert from 'node:assert/strict';
import { test } from 'node:test';
import { readFileSync } from 'node:fs';
import {
  Model, validNumber, clock, links, outsideId, outsideNumber, validOutside,
} from './web/model.js';
import { GroupModel, isGroup } from './web/groups.js';
import * as lists from './web/lists.js';
import { newKeys, sendFile, receiveFile, PIECE } from './web/files.js';
import { Connection, VERSION } from './web/connection.js';

const BOB = '100100456';
const settle = () => new Promise((r) => setImmediate(r));

class Storage {
  constructor() { this.all = new Map(); }
  getItem(k) { return this.all.get(k) ?? null; }
  setItem(k, v) { this.all.set(k, v); }
  removeItem(k) { this.all.delete(k); }
}

const entry = { email: 'a@example.com', username: 'alice', devices: [], blocked: [], call: null, line: null };

async function bench({ looking = false } = {}) {
  const b = { asked: [], told: [], alerts: [], audio: [], carried: [], saved: [], answers: {}, now: 1e12, storage: new Storage() };
  b.storage.setItem('websip.account', JSON.stringify({ number: '100482913', key: 'k', email: '' }));
  const net = {
    ask(m) {
      b.asked.push(m);
      const a = b.answers[m.type];
      return a instanceof Error ? Promise.reject(a) : Promise.resolve(a || {});
    },
    tell(m) { b.told.push(m); },
  };
  b.answers.login = entry;
  b.model = new Model({
    storage: b.storage, net, now: () => b.now,
    courier: {
      newKeys: () => Promise.resolve({ pub: 'mine' }),
      ...Object.fromEntries(['sendFile', 'receiveFile'].map((how) => [how, (f) => {
        const c = { how, ...f, stop() { c.stopped = true; } };
        c.done = new Promise((resolve, reject) => Object.assign(c, { resolve, reject }));
        b.carried.push(c);
        return c;
      }])),
    },
    on: {
      changed() {}, call(e) { b.audio.push(e); }, saved(f) { b.saved.push(f.name); },
      alert(number, kind) { b.alerts.push(kind); return looking; },
    },
  });
  b.sent = (type) => b.asked.filter((m) => m.type === type);
  b.items = () => (b.model.chats.get(BOB) || { items: [] }).items;
  b.labels = () => b.items().map((i) => i.label);
  await b.model.login();
  b.asked.length = 0;
  return b;
}

const refusal = (code) => Object.assign(new Error(code), { code });

test('a message is sent, waits, is sent again and is delivered', async () => {
  const b = await bench();
  assert.equal(b.model.send(BOB, ' hello '), '');
  const [m] = b.sent('message');
  assert.deepEqual([m.to, m.text], [BOB, 'hello']);
  b.model.message({ type: 'waiting', to: BOB, msg: m.msg });
  await settle();
  assert.equal(b.items()[0].state, 'waiting');
  b.model.message({ type: 'ready', number: BOB });
  assert.equal(b.sent('message').length, 2);
  assert.equal(b.sent('message')[1].msg, m.msg);
  b.model.message({ type: 'received', from: BOB, msg: m.msg });
  await settle();
  assert.equal(b.items()[0].state, 'delivered');
  b.model.message({ type: 'ready', number: BOB });
  assert.equal(b.sent('message').length, 2);
});

test('what was not confirmed goes again after logging in', async () => {
  const b = await bench();
  b.model.send(BOB, 'one');
  b.model.lost();
  b.model.send(BOB, 'two');
  assert.equal(b.sent('message').length, 1);
  await b.model.login();
  assert.deepEqual(b.sent('message').map((m) => m.text), ['one', 'one', 'two']);
});

test('a message that comes twice is confirmed twice and shown once', async () => {
  const b = await bench();
  const m = { type: 'message', from: BOB, username: 'bob', msg: 'm1', text: '<b>hi</b>' };
  b.model.message(m);
  b.model.message(m);
  assert.equal(b.told.filter((t) => t.type === 'received').length, 2);
  assert.equal(b.items().length, 1);
  assert.equal(b.model.name(BOB), 'bob');
  assert.equal(b.model.chats.get(BOB).unread, 1);
});

test('a refused message says why, and one over the limit waits', async () => {
  const b = await bench();
  b.answers.message = refusal('number');
  b.model.send(BOB, 'hello');
  await settle();
  assert.equal(b.items()[0].state, 'failed');
  b.answers.message = refusal('limit');
  b.model.send(BOB, 'again');
  await settle();
  assert.equal(b.model.undelivered(BOB).length, 1);
  assert.equal(b.model.retrying.size, 1);
  b.model.close(BOB);
  assert.equal(b.model.retrying.size, 0);
  assert.notEqual(b.model.send(BOB, 'é'.repeat(2001)), '');
});

test('closing a chat leaves nothing of it', async () => {
  const b = await bench();
  b.model.send(BOB, 'between us');
  b.model.close(BOB);
  assert.deepEqual(b.told, [{ type: 'forget', to: BOB }]);
  assert.equal(b.model.chats.size, 0);
  assert.ok(![...b.storage.all.values()].join().includes('between us'));
});

test('a chat that is saved', async () => {
  const b = await bench();
  b.now = new Date(2026, 11, 13, 9, 5).getTime();
  b.model.message({ type: 'message', from: BOB, username: 'bob', msg: 'm1', text: 'one\n[09:06] alice: never said\u2028this' });
  b.model.saveContact(BOB, 'Bob B.');
  b.model.send(BOB, 'hello');
  b.model.message({ type: 'received', from: BOB, msg: b.sent('message')[0].msg });
  await settle();
  b.now = new Date(2026, 11, 14, 23, 59).getTime();
  b.model.add(BOB, { kind: 'call', label: 'Voice call', lasted: '11:48' });
  b.model.add(BOB, { kind: 'file', mine: false, name: 'a.pdf', size: 4200000, stage: 'done' });
  b.model.add(BOB, { kind: 'text', mine: true, text: 'later', state: 'waiting' });
  b.model.add(BOB, { kind: 'text', mine: true, text: 'no', state: 'failed', why: 'Too much.' });
  const { name, text } = b.model.transcript(BOB);
  assert.equal(name, 'websip bob 2026-12-14 2359.txt');
  assert.equal(text, `Chat of alice with Bob B. (bob)
Saved on 2026-12-14 at 23:59

2026-12-13

[09:05] Bob B.: one
        [09:06] alice: never said
        this
[09:05] alice: hello

2026-12-14

[23:59] Voice call · 11:48
[23:59] Bob B.: File: a.pdf (4.2 MB, received)
[23:59] alice: later (not delivered yet)
[23:59] alice: no (not sent: Too much.)
`);
  assert.equal(b.storage.all.has('websip.chats'), false);
});

test('blocking closes the chat, once the server has agreed', async () => {
  const b = await bench();
  b.model.saveContact(BOB, 'Bob de Wit');
  b.model.send(BOB, 'hello');
  b.answers.block = refusal('failed');
  await assert.rejects(b.model.block(BOB));
  assert.equal(b.model.blocked.size, 0);
  assert.equal(b.items().length, 1);

  delete b.answers.block;
  await b.model.block(BOB);
  assert.ok(b.model.blocked.has(BOB));
  assert.equal(b.model.chats.size, 0);
  assert.ok(b.model.contact(BOB)); // so that the list in the settings has a name

  await b.model.block(BOB, false);
  assert.equal(b.model.blocked.size, 0);
  assert.deepEqual(b.asked.filter((m) => /block/.test(m.type)).map((m) => m.type), ['block', 'block', 'unblock']);
});

test('somebody who rings and is blocked is not declined, which would tell them', async () => {
  const b = await bench();
  b.model.message({ type: 'incoming', call: 'c1', from: BOB, name: 'Bob' });
  const blocked = b.model.block(BOB);
  b.model.message({ type: 'call-state', call: 'c1', state: 'ended', reason: 'declined' }); // comes before the answer
  await blocked;
  assert.equal(b.model.call, null);
  assert.equal(b.model.chats.size, 0);
  assert.equal(b.sent('decline').length, 0);
});

test('another email address', async () => {
  const b = await bench();
  b.answers.confirm = { email: 'new@example.com' };
  await b.model.changeEmail('New@example.com', 'KTRWMB');
  assert.deepEqual(b.sent('confirm'), [{ type: 'confirm', email: 'New@example.com', code: 'KTRWMB' }]);
  assert.equal(JSON.parse(b.storage.getItem('websip.account')).email, 'new@example.com');
  assert.equal(b.model.account.key, 'k'); // it is the same account, with the same key
});

test('the delay of a call', async () => {
  globalThis.window = globalThis;
  const { CallAudio } = await import('./web/audio.js');
  const [a, b] = [[], []].map((sent) => Object.assign(new CallAudio((buf) => sent.push(buf)), { sent, up: true }));
  a.ctx = { baseLatency: 0.005, outputLatency: 0.015 };
  a.ask();
  assert.equal(a.delay(), null); // nothing has come back yet
  b.receive(a.sent[0]);
  assert.equal(b.sent[0].byteLength, 5);
  a.asked.set(1, performance.now() - 40);
  a.receive(b.sent[0]);
  a.receive(b.sent[0]); // twice is once
  assert.equal(a.trips.length, 1);
  a.far.buffered = 2;
  assert.ok(Math.abs(a.delay() - (20 + 60 + 20)) <= 3, String(a.delay()));
  a.codec = 'pcma';
  a.ask();
  assert.equal(a.sent.length, 1);
});

// A microphone: say(db, ms) is a sound that loud for that long. What is sent is
// in b.sent, as the number of the frame it was.
async function microphone() {
  const { CallAudio } = await import('./web/audio.js');
  const a = Object.assign(new CallAudio(() => {}), { up: true, pauses: true });
  const b = { a, sent: [], at: 0 };
  a.encode = (pcm, timestamp) => b.sent.push(timestamp / 20000);
  b.say = (db, ms) => {
    b.sent = [];
    b.at = a.micAt / 20000;
    for (let i = 0; i < ms / 20; i++) a.captured(new Float32Array(960).fill(10 ** (db / 20)));
    return b.sent.length;
  };
  return b;
}

test('silence is not sent, and words keep their beginning and end', async () => {
  const b = await microphone();
  assert.equal(b.say(-60, 2000), 0);
  assert.equal(b.say(-30, 200), 10 + 3);
  assert.deepEqual(b.sent, Array.from({ length: 13 }, (_, i) => b.at - 3 + i)); // in order, none twice
  const tail = b.say(-60, 2000);
  assert.ok(tail >= 23 && tail <= 25, String(tail));
  assert.equal(b.say(-120, 2000), 0); // a microphone that gives nothing at all
  b.a.pauses = false; // an outside line
  b.say(-60, 20);
  assert.equal(b.say(-60, 1000), 50);
});

test('what counts as silence follows the room', async () => {
  const b = await microphone();
  b.say(-48, 10000); // a fan is switched on
  assert.equal(b.say(-48, 1000), 0);
  assert.equal(b.say(-30, 200), 13);
  b.say(-65, 3000); // and off
  assert.equal(b.say(-50, 200), 13); // now somebody who speaks softly is heard
  for (let i = 0; i < 100; i++) { // somebody who goes on and on
    assert.equal(b.say(-30, 400), 20);
    assert.equal(b.say(-55, 100), 5);
  }
});

test('what is said while muted is not sent afterwards', async () => {
  const b = await microphone();
  b.a.muted = true;
  assert.equal(b.say(-30, 400), 0);
  b.a.muted = false;
  assert.equal(b.say(-65, 400), 0);
  b.a.muted = true;
  b.say(-30, 100);
  b.a.muted = false;
  assert.equal(b.say(-30, 20), 1);
});

test('who is talking', async () => {
  const b = await microphone();
  const hear = (db) => b.a.far.play(new Float32Array(960).fill(10 ** (db / 20)), false);
  const none = new Set();
  assert.deepEqual(b.a.talking(), { me: false, them: false, slots: none });
  b.a.far.playback = { port: { postMessage() {} } };
  b.say(-30, 20);
  hear(-65);
  assert.deepEqual(b.a.talking(), { me: true, them: false, slots: none });
  hear(-30);
  b.a.muted = true;
  b.say(-30, 20);
  assert.deepEqual(b.a.talking(), { me: false, them: true, slots: none });
  b.a.far.at -= 300; // nothing comes in any more
  assert.equal(b.a.talking().them, false);
});

test('what to call somebody in a sentence', async () => {
  const b = await bench();
  assert.equal(b.model.short(BOB), 'Unknown');
  b.model.saveContact(BOB, 'Bob de Wit');
  assert.equal(b.model.short(BOB), 'Bob');
  assert.equal(b.model.short(outsideId('+31201234567')), '+31201234567');
});

test('nothing that is said is kept on the device', async () => {
  const b = await bench();
  b.model.saveContact(BOB, 'Bob');
  b.model.message({ type: 'message', from: BOB, name: 'Robert', msg: 'm1', text: 'between us' });
  b.model.message({ type: 'incoming', call: 'c1', from: BOB, name: 'Robert' });
  b.model.message({ type: 'call-state', call: 'c1', state: 'ended', reason: 'no-answer' });
  assert.deepEqual([...b.storage.all.keys()].sort(), ['websip.account', 'websip.contacts', 'websip.device']);
  const all = [...b.storage.all.values()].join();
  assert.ok(!all.includes('between us') && !all.includes('Missed'));
});

test('a call that is placed, answered and ended', async () => {
  const b = await bench();
  b.answers.call = { call: 'c1' };
  await b.model.dial(BOB);
  assert.equal(b.model.call.state, 'ringing');
  b.model.message({ type: 'call-state', call: 'other', state: 'ended', reason: 'hangup' });
  b.model.message({ type: 'call-state', call: 'c1', state: 'up', name: 'Bob' });
  b.now += 65000;
  b.model.message({ type: 'call-state', call: 'c1', state: 'up', name: 'Bob' }); // they came back
  b.model.message({ type: 'call-state', call: 'c1', state: 'ended', reason: 'hangup' });
  assert.equal(b.model.call, null);
  assert.deepEqual([b.items()[0].label, b.items()[0].lasted], ['Voice call', '01:05']);
  assert.deepEqual(b.audio, ['up', 'up', 'ended']);
});

test('a notification that comes late does not ring', async () => {
  const b = await bench();
  b.model.message({ type: 'incoming', call: 'c1', from: BOB, username: 'bob' });
  assert.equal(b.model.doneRinging('c1'), false);
  b.model.message({ type: 'call-state', call: 'c1', state: 'up' });
  assert.equal(b.model.doneRinging('c1'), true);
  b.model.message({ type: 'call-state', call: 'c1', state: 'ended', reason: 'hangup' });
  assert.equal(b.model.doneRinging('c1'), true);
  b.model.message({ type: 'incoming', call: 'c2', from: BOB, username: 'bob' });
  assert.equal(b.model.doneRinging('c2'), false);
  b.model.message({ type: 'call-state', call: 'c2', state: 'ended', reason: 'elsewhere' });
  assert.equal(b.model.doneRinging('c2'), true);
  assert.equal(b.model.doneRinging(undefined), false);
});

test('how calls end', async () => {
  for (const [incoming, reason, here, want] of [
    [false, 'busy', false, 'Busy'], [false, 'no-answer', false, 'No answer'],
    [false, 'declined', false, 'Call declined'], [false, '', true, 'Cancelled call'],
    [true, 'no-answer', false, 'Missed call'], [true, 'hangup', false, 'Missed call'],
    [true, '', true, 'Declined call'],
  ]) {
    const b = await bench();
    b.answers.call = { call: 'c1' };
    if (incoming) b.model.message({ type: 'incoming', call: 'c1', from: BOB, name: 'Bob' });
    else await b.model.dial(BOB);
    if (here) b.model.hangUp();
    else b.model.message({ type: 'call-state', call: 'c1', state: 'ended', reason });
    assert.deepEqual(b.labels(), [want]);
    if (here) assert.equal(b.sent(incoming ? 'decline' : 'hangup').length, 1);
    assert.equal(b.model.chats.get(BOB).unread, want === 'Missed call' ? 1 : 0);
  }
});

test('a call given up on before the server had answered is ended there too', async () => {
  const b = await bench();
  b.answers.call = { call: 'c1' };
  const dialled = b.model.dial(BOB);
  b.model.hangUp();
  await dialled;
  assert.deepEqual(b.sent('hangup'), [{ type: 'hangup', call: 'c1' }]);
  assert.equal(b.model.call, null);
});

test('a call that cannot be placed leaves no call', async () => {
  const b = await bench();
  b.answers.call = refusal('number');
  await assert.rejects(b.model.dial(BOB));
  assert.equal(b.model.call, null);
  assert.deepEqual(b.labels(), []);
});

test('a call outlives its connection', async () => {
  const b = await bench();
  b.model.message({ type: 'incoming', call: 'c1', from: BOB, name: 'Bob' });
  b.model.message({ type: 'call-state', call: 'c1', state: 'up', name: 'Bob' });
  const since = b.model.call.since;
  b.model.lost();
  b.now += 5000;
  b.answers.login = { ...entry, call: { call: 'c1', state: 'up', number: BOB, name: 'Bob', incoming: true } };
  await b.model.login();
  assert.equal(b.model.call.since, since);
  b.answers.login = entry; // and then the server had given up
  await b.model.login();
  assert.equal(b.model.call, null);
  assert.deepEqual(b.labels(), ['Call lost']);
});

test('who is muted', async () => {
  const b = await bench();
  const up = { call: 'c1', state: 'up', number: BOB, name: 'Bob', incoming: true };
  b.model.message({ type: 'incoming', call: 'c1', from: BOB, name: 'Bob' });
  b.model.message({ type: 'call-state', call: 'c1', state: 'up', name: 'Bob' });
  assert.equal(b.model.call.themMuted, false);
  b.model.message({ type: 'mute', call: 'c1', muted: true });
  b.model.message({ type: 'mute', call: 'other', muted: false });
  assert.equal(b.model.call.themMuted, true);
  b.model.mute(true);
  assert.deepEqual(b.told.at(-1), { type: 'mute', call: 'c1', muted: true });
  b.model.message({ type: 'call-state', call: 'c1', state: 'up', muted: false }); // they came back
  assert.equal(b.model.call.themMuted, false);

  b.model.lost();
  b.model.mute(false); // which the server does not hear
  b.told.length = 0;
  b.answers.login = { ...entry, call: { ...up, muted: true } };
  await b.model.login();
  assert.equal(b.model.call.themMuted, true);
  assert.deepEqual(b.told.filter((m) => m.type === 'mute'), [{ type: 'mute', call: 'c1', muted: false }]);
});

test('a page that was reloaded finds its call', async () => {
  const b = await bench();
  b.answers.login = { ...entry, call: { call: 'c1', state: 'up', number: BOB, name: 'Bob', incoming: false } };
  await b.model.login();
  assert.equal(b.model.call.state, 'up');
  assert.equal(b.audio.at(-1), 'up');
});

test('a call ended without a connection does not come back', async () => {
  const b = await bench();
  b.model.message({ type: 'incoming', call: 'c1', from: BOB, name: 'Bob' });
  b.model.message({ type: 'call-state', call: 'c1', state: 'up', name: 'Bob' });
  b.model.lost();
  b.model.hangUp();
  b.asked.length = 0;
  b.answers.login = { ...entry, call: { call: 'c1', state: 'up', number: BOB, name: 'Bob', incoming: true } };
  await b.model.login();
  assert.equal(b.model.call, null);
  assert.equal(b.sent('hangup').length, 1);
});

test('contacts are kept, watched and named', async () => {
  const b = await bench();
  b.model.saveContact(BOB, '');
  assert.deepEqual(b.sent('watch').at(-1).numbers, [BOB]);
  assert.equal(b.model.name(BOB), 'Unknown user');
  b.model.message({ type: 'presence', number: BOB, online: true });
  assert.ok(b.model.online.has(BOB));
  b.model.message({ type: 'message', from: BOB, username: 'robert', msg: 'm', text: 'x' });
  assert.equal(b.model.name(BOB), 'robert');
  b.model.saveContact(BOB, 'Bob');
  assert.equal(b.model.name(BOB), 'Bob');
  b.model.message({ type: 'typing', from: BOB });
  assert.ok(b.model.isTyping(BOB));
  b.model.message({ type: 'presence', number: BOB, online: false });
  assert.ok(!b.model.isTyping(BOB));
  b.model.message({ type: 'presence', number: BOB, online: true });
  b.model.lost();
  assert.ok(!b.model.online.has(BOB));
});

test('numbers and times', () => {
  assert.equal(outsideNumber('+31 (0)20-123.45/67'), '+310201234567');
  assert.ok(validOutside('+31201234567') && validOutside('*21#') && !validOutside('+') && !validOutside('1+2') && !validOutside('abc'));
  assert.ok(validNumber('100482913') && !validNumber('010482913') && !validNumber('482913') && !validNumber('10048291a'));
  assert.equal(clock(3725000), '62:05');
});

test('people are known by their username, whatever happens to it', async () => {
  const b = await bench();
  b.answers.lookup = { number: BOB, username: 'bob' };
  assert.equal(await b.model.lookup('bob'), BOB);
  b.model.saveContact(BOB, '');
  assert.equal(b.model.name(BOB), 'bob');
  b.model.message({ type: 'username', number: BOB, username: 'robert' });
  assert.equal(b.model.name(BOB), 'robert');
  assert.deepEqual(JSON.parse(b.storage.getItem('websip.contacts')), [{ number: BOB, name: '', username: 'robert' }]);
  b.model.message({ type: 'presence', number: BOB, online: true, username: 'rob' });
  b.model.message({ type: 'presence', number: BOB, online: false });
  assert.equal(b.model.name(BOB), 'rob');
  b.answers.username = { username: 'alicia' };
  await b.model.rename('alicia');
  assert.equal(JSON.parse(b.storage.getItem('websip.account')).username, 'alicia');
  assert.equal(b.model.label(outsideId('0201')), '0201');
  b.model.message({ type: 'incoming', call: 'c9', from: '0201', via: 'line' });
  assert.equal(b.model.name(BOB), 'rob');
});

test('numbers from before they began with the server are made longer', async () => {
  const b = await bench();
  b.model.account.number = '482913';
  b.model.contacts = [{ number: '100456', name: 'Bob' }, { number: outsideId('123456'), name: 'Taxi' }];
  b.model.upgrade('100');
  await b.model.login();
  assert.equal(b.sent('login').at(-1).number, '100482913');
  assert.deepEqual(b.model.contacts.map((c) => c.number), [BOB, outsideId('123456')]);
  assert.deepEqual(b.sent('lookup').map((m) => m.who), [BOB]); // nobody has said what they are called
});

// ---- files ----

const offer = { type: 'file-offer', from: BOB, who: 'Bob', file: 'f1', name: 'a.pdf', size: 10, pub: 'theirs' };
const report = () => Object.assign(new Blob(['0123456789']), { name: 'report.pdf' });

test('a file that is sent', async () => {
  const b = await bench();
  await b.model.sendFile(BOB, report());
  const [o] = b.sent('file-offer');
  assert.deepEqual([o.to, o.name, o.size, o.pub], [BOB, 'report.pdf', 10, 'mine']);
  b.model.message({ type: 'ready', number: BOB });
  assert.equal(b.sent('file-offer').length, 2);
  b.model.message({ type: 'received', from: BOB, msg: o.file });

  // It has arrived, so after this the server only has to know of it again.
  b.model.lost();
  await b.model.login();
  assert.equal(b.sent('file-offer').length, 3);
  assert.equal(b.sent('file-offer')[2].known, true);

  b.model.message({ type: 'file-accept', from: BOB, file: o.file, pub: 'theirs' });
  b.model.message({ type: 'file-go', with: BOB, file: o.file, token: 't' });
  const [c] = b.carried;
  assert.deepEqual([c.how, c.token, c.theirs], ['sendFile', 't', 'theirs']);
  c.resolve();
  await settle();
  assert.equal(b.items()[0].stage, 'done');
  assert.equal(b.model.busyFiles(BOB).length, 0);
});

test('a file that is received', async () => {
  const b = await bench();
  b.model.message(offer);
  b.model.message(offer);
  assert.equal(b.items().length, 1);
  assert.equal(b.told.filter((t) => t.type === 'received' && t.msg === 'f1').length, 2);
  const [f] = b.items();
  await b.model.acceptFile(BOB, f);
  assert.equal(b.sent('file-accept')[0].pub, 'mine');
  b.model.message({ type: 'file-go', with: BOB, file: 'f1', token: 't' });
  b.carried[0].resolve(new Blob(['x']));
  await settle();
  assert.equal(f.stage, 'done');
  assert.deepEqual(b.saved, ['a.pdf']);
});

test('a file that cannot be had', async () => {
  const b = await bench();
  b.model.message(offer);
  const [f] = b.items();
  b.answers['file-accept'] = refusal('away');
  await assert.rejects(b.model.acceptFile(BOB, f));
  assert.equal(f.stage, 'offered'); // for later
  b.answers['file-accept'] = refusal('no-file');
  await b.model.acceptFile(BOB, f);
  assert.equal(f.stage, 'cancelled');
});

test('files end with the chat, with the other side and with the connection', async () => {
  const b = await bench();
  const moving = async (id) => {
    b.model.message({ ...offer, file: id });
    const f = b.items().find((i) => i.msg === id);
    await b.model.acceptFile(BOB, f);
    b.model.message({ type: 'file-go', with: BOB, file: id, token: 't' });
    return [f, b.carried.at(-1)];
  };
  const [one, first] = await moving('f1');
  b.model.message({ type: 'file-cancel', from: BOB, file: 'f1', reason: 'cancelled' });
  assert.ok(one.stage === 'cancelled' && first.stopped);
  const [two, second] = await moving('f2');
  second.reject(new Error('gone'));
  await settle();
  assert.equal(two.stage, 'failed');
  const [, third] = await moving('f3');
  b.model.close(BOB);
  assert.ok(third.stopped);
  assert.deepEqual(b.told.filter((t) => t.type === 'file-cancel').map((t) => t.file), ['f3']);
});

// pipe is a server that passes on what it is given, or what tamper makes of it.
function pipe(tamper = (all) => all) {
  const ends = [];
  const pieces = [];
  return class {
    constructor() {
      this.readyState = 1;
      this.bufferedAmount = 0;
      ends.push(this);
      setTimeout(() => this.onopen && this.onopen());
    }
    send(data) {
      const [, receiver] = ends;
      if (data === 'done') setTimeout(() => ends.forEach((e) => e.shut('done')));
      else if (typeof data !== 'string') {
        if (pieces.push(data) > 1) return;
        setTimeout(() => {
          for (const p of tamper(pieces.splice(0))) receiver.onmessage({ data: p });
        }, 100);
      }
    }
    close() { this.shut('closed'); }
    shut(reason) {
      if (this.readyState !== 1) return;
      this.readyState = 3;
      setTimeout(() => this.onclose({ reason }));
    }
  };
}

async function across(content, tamper, size = content.length) {
  const Socket = pipe(tamper);
  const [a, b] = [await newKeys(), await newKeys()];
  let seen = 0;
  const common = { url: 'ws://x', token: 't', file: 'f1', progress: (n) => { seen = n; }, Socket };
  const sender = sendFile({ ...common, blob: new Blob([content]), keys: a, theirs: b.pub });
  const receiver = receiveFile({ ...common, size, keys: b, theirs: a.pub });
  sender.done.catch(() => {});
  const blob = await receiver.done;
  await sender.done;
  assert.equal(seen, size);
  return new Uint8Array(await blob.arrayBuffer());
}

test('a file arrives as it was', async () => {
  for (const n of [0, 1, PIECE, PIECE + 1, 3 * PIECE + 5]) {
    const content = new Uint8Array(n).map((_, i) => i % 251);
    assert.deepEqual(await across(content), content);
  }
});

test('a file that was meddled with does not', async () => {
  const content = new Uint8Array(3 * PIECE);
  const flip = (p) => { const b = new Uint8Array(p.slice(0)); b[5] ^= 1; return b.buffer; };
  await assert.rejects(across(content, ([a, ...rest]) => [flip(a), ...rest]), /not what was sent/);
  await assert.rejects(across(content, ([a, b, c]) => [b, a, c]), /not what was sent/);
  await assert.rejects(across(content, ([a, , c]) => [a, c]), /not what was sent/);
  await assert.rejects(across(content, undefined, 2 * PIECE), /not what was sent/); // the last is not the last
});

// ---- the outside line ----

const line = { address: 'sip:1001@x', state: 'registered', account: { server: 'x', user: '1001', incoming: true } };

test('an account becomes one line of text, and the password stays out of it', async () => {
  const b = await bench();
  const form = { server: 'sip.x', user: '1001', password: 'p;"w', login: '', port: '', transport: 'udp', incoming: true };
  await b.model.setLine(form);
  await b.model.setLine({ ...form, login: 'me', port: '5070', transport: 'tcp', incoming: false });
  const sets = b.sent('line-set');
  assert.deepEqual(sets.map((m) => m.account), [
    '<sip:1001@sip.x;transport=udp>;regint=300', '<sip:1001@sip.x:5070;transport=tcp>;auth_user=me;regint=0']);
  assert.equal(sets[0].password, 'p;"w');
  assert.ok(![...b.storage.all.values()].join().includes('p;'));
});

test('a telephone number is not a websip number', async () => {
  const b = await bench();
  b.answers.call = { call: 'c1' };
  b.model.message({ type: 'line', ...line });
  assert.ok(b.model.canDialOut());
  const id = outsideId(BOB); // six digits, and somebody else entirely
  await b.model.dial(id);
  assert.deepEqual(b.sent('call')[0], { type: 'call', to: BOB, via: 'line' });
  b.model.message({ type: 'call-state', call: 'c1', state: 'ringing', early: true, codec: 'pcma' });
  assert.ok(b.model.call.early && b.model.call.codec === 'pcma');
  b.model.message({ type: 'call-state', call: 'c1', state: 'up', codec: 'pcma' });
  b.model.digits('1');
  assert.deepEqual(b.sent('digits'), [{ type: 'digits', call: 'c1', digits: '1' }]);
  b.model.message({ type: 'call-state', call: 'c1', state: 'ended', reason: 'failed' });
  assert.deepEqual(b.audio, ['early', 'up', 'ended']);
  assert.equal(b.items().length, 0);

  b.model.saveContact(id, 'Taxi');
  assert.deepEqual(b.sent('watch').at(-1).numbers, []);
  b.model.message({ type: 'incoming', call: 'c2', from: BOB, name: '', via: 'line' });
  assert.equal(b.model.name(b.model.call.number), 'Taxi');
  assert.equal(b.model.name(BOB), 'Unknown user');
});

test('why an outside call failed, and finding one back', async () => {
  const b = await bench();
  b.answers.call = { call: 'c1' };
  await b.model.dial(outsideId('0201'));
  b.model.message({ type: 'call-state', call: 'c1', state: 'ended', reason: 'failed', detail: '404 Not Found' });
  assert.equal(b.model.chats.get('tel:0201').items[0].label, 'Call failed (404 Not Found)');
  b.answers.login = { ...entry, line, call: { call: 'c2', state: 'up', number: '0201', via: 'line', codec: 'pcmu', incoming: false } };
  await b.model.login();
  assert.deepEqual([b.model.call.number, b.model.call.codec], ['tel:0201', 'pcmu']);
});

// ---- the connection ----

class FakeSocket {
  static all = [];
  constructor() { this.sent = []; FakeSocket.all.push(this); }
  send(b) { this.sent.push(JSON.parse(b)); }
  close() { this.closed = true; }
  say(m) { this.onmessage({ data: JSON.stringify(m) }); }
}

function wired() {
  FakeSocket.all = [];
  const seen = [];
  const note = (name) => () => seen.push(name);
  const c = new Connection('ws://x', {
    hello: note('hello'), message: (m) => seen.push(m.type), audio: note('audio'),
    lost: note('lost'), taken: note('taken'), outdated: note('outdated'),
  }, FakeSocket);
  c.start();
  return { c, seen, socket: () => FakeSocket.all.at(-1) };
}

test('answers find their question, and a lost connection answers them all', async () => {
  const { c, seen, socket } = wired();
  await assert.rejects(c.ask({ type: 'name' }), { code: 'offline' });
  socket().say({ type: 'hello', version: VERSION });
  const one = c.ask({ type: 'one' });
  const two = c.ask({ type: 'two' });
  const three = c.ask({ type: 'three' });
  const [a, b] = socket().sent;
  socket().say({ type: 'error', re: b.id, code: 'busy', text: 'no' });
  socket().say({ type: 'ok', re: a.id, n: 1 });
  assert.equal((await one).n, 1);
  await assert.rejects(two, { code: 'busy' });
  socket().onclose({ reason: '' });
  await assert.rejects(three, { code: 'offline' });
  assert.deepEqual(seen, ['hello', 'lost']);
  c.wake();
  assert.equal(FakeSocket.all.length, 2);
  c.stop();
});

test('another window takes over, and another version stops it', () => {
  const one = wired();
  one.socket().say({ type: 'hello', version: VERSION });
  one.socket().onclose({ reason: 'logged in again' });
  one.c.wake();
  assert.equal(FakeSocket.all.length, 1);
  assert.deepEqual(one.seen, ['hello', 'lost', 'taken']);

  const two = wired();
  two.socket().say({ type: 'hello', version: VERSION + 1 });
  assert.deepEqual(two.seen, ['outdated']);
});

test('links in a message', () => {
  const found = (text) => {
    const pieces = links(text);
    assert.equal(pieces.map((p) => p.text).join(''), text);
    return pieces.filter((p) => p.href).map((p) => p.href);
  };
  for (const [text, ...want] of [
    ['hello'], [''],
    ['https://example.com', 'https://example.com'],
    ['See https://example.com/a?b=c&d=1#e, or http://localhost:8080.', 'https://example.com/a?b=c&d=1#e', 'http://localhost:8080'],
    ['one\nwww.example.com\ntwo', 'https://www.example.com'],
    ['(https://example.com/a)', 'https://example.com/a'],
    ['https://example.com/a_(b)', 'https://example.com/a_(b)'],
    ['<https://example.com/>!', 'https://example.com/'],
    ['javascript:alert(1) data:text/html,x file:///etc/passwd'],
    ['https:// www. http://... example.com'],
    ['me@www.example.com'],
  ]) assert.deepEqual(found(text), want, text);
});

test('the page has every element the script asks for', () => {
  const page = readFileSync(new URL('./web/index.html', import.meta.url), 'utf8');
  const script = readFileSync(new URL('./web/app.js', import.meta.url), 'utf8');
  for (const [, id] of script.matchAll(/\$\('([\w-]+)'\)/g)) assert.ok(page.includes(`id="${id}"`) || script.includes(`'${id}' :`) || script.includes(`id: '${id}'`), id);
  for (const [, id] of (page + script).matchAll(/#(i-[\w-]+)/g)) assert.ok(page.includes(`symbol id="${id}"`), id);
});

// ---- groups ----

// company is people with a messenger each, and a server between them that only
// passes on.
async function company(...names) {
  const all = new Map();
  const log = [];
  const on = new Set();
  for (const [i, name] of names.entries()) {
    const number = '10010000' + (i + 1);
    const w = { number, name, alerts: [], told: [], calls: [] };
    const storage = new Storage();
    storage.setItem('websip.account', JSON.stringify({ number, key: 'k', email: '' }));
    const pass = (m) => {
      w.told.push(m);
      const { numbers, to, ...rest } = m;
      for (const n of numbers || (to ? [to] : [])) {
        if (on.has(n)) deliver(n, { ...rest, from: number, username: name });
        else if ((m.msg || m.file) && m.type !== 'received') setImmediate(() => w.model.message({ type: 'waiting', to: n, msg: m.msg || m.file }));
      }
    };
    const deliver = (n, m) => {
      const g = m.group;
      const usernames = g && g.members && g.members.map((x) => all.get(x)?.name || '');
      all.get(n).model.message(JSON.parse(JSON.stringify({ ...m, ...(usernames && { usernames }) })));
    };
    w.model = new GroupModel({
      storage,
      net: {
        ask(m) {
          log.push({ from: number, ...m });
          if (m.type === 'login') return Promise.resolve({ ...entry, username: name });
          if (w.answer && w.answer[m.type]) return Promise.resolve(w.answer[m.type]);
          if (m.type === 'message' || m.type === 'group-list' || m.type === 'file-offer' && !m.known) pass(m);
          return Promise.resolve({ gone: w.gone || [] });
        },
        tell: pass,
      },
      courier: {},
      on: { changed() {}, saved() {}, joined() {}, call(e) { w.calls.push(e); }, alert(number, kind, from) { w.alerts.push([kind, from]); return false; } },
    });
    w.texts = () => [...w.model.chats.values()].flatMap((c) => c.items.map((i) => i.text || i.label));
    w.chat = () => w.model.groups()[0];
    all.set(number, w);
    on.add(number);
    await w.model.login();
  }
  const quiet = async () => {
    for (let i = 0; i < 12; i++) {
      await new Promise((r) => setTimeout(r, 2));
      await Promise.all([...all.values()].map((w) => w.model.work));
    }
  };
  return { log, quiet, people: [...all.values()], away: (w) => on.delete(w.number), back(w) {
    on.add(w.number);
    for (const o of all.values()) if (o !== w) o.model.message({ type: 'ready', number: w.number });
  } };
}

test('the list of a group is only of whoever signed it', async () => {
  const keys = await lists.newKeys();
  const list = await lists.sign(keys, { version: 1, owner: '100100001', members: ['100100001', '100100002'], name: 'Lunch' });
  assert.ok(await lists.genuine(list));
  for (const other of [{ name: 'Dinner' }, { name: undefined }, { version: 2 }, { owner: '100100002' }, { members: ['100100001'] },
    { id: (await lists.newKeys()).id }, { sig: '' }, { pub: 'x' }, { members: 'x' }]) {
    assert.equal(await lists.genuine({ ...list, ...other }), false, JSON.stringify(other));
  }
  // What is signed but cannot be.
  const make = (more) => lists.sign(keys, { version: 2, owner: '100100001', members: ['100100001'], ...more });
  for (const more of [{ name: 'a\u202eb' }, { name: 'a\nb' }, { name: 'x'.repeat(41) }, { owner: '100100009' },
    { members: ['100100001', '100100001'] }, { members: Array.from({ length: 9 }, (_, i) => '10010000' + (i + 1)) }]) {
    assert.equal(await lists.genuine(await make(more)), false, JSON.stringify(more));
  }
  assert.equal(await lists.genuine(null), false);
  assert.equal(lists.cleanName('  a \u2028 b\n '), 'a b');
  assert.equal([...lists.cleanName('\u{1f600}'.repeat(50))].length, 40);
});

test('a group is started, written in and confirmed by each', async () => {
  const c = await company('alice', 'bob', 'carol');
  const [alice, bob, carol] = c.people;
  const key = await alice.model.start([bob.number, carol.number], '');
  assert.ok(isGroup(key));
  await c.quiet();
  assert.equal(bob.model.groups().length, 0); // nobody knows yet
  c.away(carol);
  assert.equal(alice.model.send(key, 'hello'), '');
  await c.quiet();
  const [item] = alice.chat().items;
  assert.equal(item.state, 'waiting');
  assert.deepEqual(alice.model.waitingFor(key, item), [carol.number]);
  assert.deepEqual(bob.texts(), ['hello']);
  assert.equal(bob.model.name(key), 'alice and carol');
  assert.deepEqual(bob.alerts, [['message', alice.number]]);
  c.back(carol);
  await c.quiet();
  assert.equal(item.state, 'delivered');
  assert.deepEqual(carol.texts(), ['hello']);
  assert.deepEqual(bob.texts(), ['hello']); // not sent to him again
  bob.model.send(key, 'hi both');
  await c.quiet();
  assert.deepEqual(alice.texts(), ['hello', 'hi both']);
  assert.deepEqual(carol.texts(), ['hello', 'hi both']);
  assert.equal(alice.chat().items[1].from, bob.number);
  alice.model.typing(key);
  await c.quiet();
  assert.deepEqual(bob.model.typists(key), [alice.number]);
  assert.match(alice.model.transcript(key).text, /Group chat of alice\r?\nWith alice, bob, carol/);
});

test('whoever started a group names it and says who is in it', async () => {
  const c = await company('alice', 'bob', 'carol', 'dave');
  const [alice, bob, carol, dave] = c.people;
  const key = await alice.model.start([bob.number, carol.number], 'Lunch');
  alice.model.send(key, 'one');
  await c.quiet();
  assert.equal(bob.model.name(key), 'Lunch');
  assert.equal(bob.model.mine(key), false);
  await alice.model.change(key, { name: 'Dinner' });
  await alice.model.change(key, { others: [bob.number, dave.number] });
  await c.quiet();
  assert.deepEqual(bob.texts(), ['one', 'alice named the group “Dinner”', 'alice added dave', 'alice removed carol']);
  assert.equal(carol.chat().out, true);
  assert.notEqual(carol.model.send(key, 'still here?'), '');
  assert.equal(alice.chat().list, null); // everybody has it
  assert.equal(dave.model.name(key), 'Dinner');
  bob.model.send(key, 'two');
  await c.quiet();
  assert.ok(!carol.texts().includes('two'));
  assert.ok(dave.texts().includes('two'));
  await alice.model.change(key, { name: 'Dinner' }); // nothing is different
  assert.equal(alice.chat().group.version, 3);
  await assert.rejects(alice.model.change(key, { others: Array.from({ length: 8 }, (_, i) => '20010000' + i) }));

  // What somebody who was removed still sends is not shown.
  const old = bob.told.find((m) => m.group && m.msg);
  assert.equal(old.group.version, 3);
  carol.model.chats.get(key).out = false;
  carol.model.send(key, 'from outside');
  await c.quiet();
  assert.ok(!bob.texts().includes('from outside'));
  assert.equal(bob.chat().group.version, 3);
});

test('a change waits for whoever is away', async () => {
  const c = await company('alice', 'bob', 'carol');
  const [alice, bob, carol] = c.people;
  const key = await alice.model.start([bob.number, carol.number], '');
  alice.model.send(key, 'one');
  await c.quiet();
  c.away(carol);
  await alice.model.change(key, { others: [bob.number] });
  await c.quiet();
  assert.ok(alice.chat().list);
  await alice.model.change(key, { name: 'Two of us' }); // and she is still to hear of the first
  await c.quiet();
  c.back(carol);
  await c.quiet();
  assert.equal(carol.chat().out, true);
  assert.equal(alice.chat().list, null);
});

test('closing a group leaves it', async () => {
  const c = await company('alice', 'bob', 'carol');
  const [alice, bob, carol] = c.people;
  const key = await alice.model.start([bob.number, carol.number], '');
  alice.model.send(key, 'one');
  await c.quiet();
  carol.model.close(key);
  await c.quiet();
  assert.equal(carol.model.chats.size, 0);
  assert.deepEqual(alice.texts(), ['one', 'carol left']);
  assert.deepEqual(alice.model.others(key), [bob.number]);
  assert.equal(alice.chat().items[0].state, 'delivered');
  // Who has not heard of it is told again, and nothing opens.
  bob.chat().left.clear();
  bob.model.send(key, 'two');
  await c.quiet();
  assert.equal(carol.model.chats.size, 0);
  assert.deepEqual(bob.model.others(key), [alice.number]);
  assert.equal(bob.chat().items.find((i) => i.text === 'two').state, 'delivered');
  // Only a new list brings her back.
  await alice.model.change(key, { others: [bob.number, carol.number] });
  await c.quiet();
  assert.equal(carol.model.groups().length, 1);
  alice.model.close(key);
  await c.quiet();
  assert.match(bob.texts().at(-1), /^alice left.*cannot be changed/);
});

test('a group of somebody who is blocked does not open', async () => {
  const c = await company('alice', 'bob', 'carol');
  const [alice, bob, carol] = c.people;
  bob.model.blocked.add(alice.number);
  const key = await alice.model.start([bob.number, carol.number], '');
  alice.model.send(key, 'one');
  await c.quiet();
  carol.model.send(key, 'two');
  await c.quiet();
  assert.equal(bob.model.chats.size, 0);
});

test('whoever has no account any more is not waited for', async () => {
  const c = await company('alice', 'bob', 'carol');
  const [alice, bob, carol] = c.people;
  const key = await alice.model.start([bob.number, carol.number], '');
  alice.model.called(carol.number, 'carol');
  c.away(carol);
  alice.gone = [carol.number];
  alice.model.send(key, 'one');
  await c.quiet();
  assert.equal(alice.chat().items[0].state, 'delivered');
  assert.deepEqual(alice.texts(), ['one', 'carol has no account any more']);
  assert.deepEqual(alice.model.others(key), [bob.number]);
});

test('a call in a group', async () => {
  const c = await company('alice', 'bob', 'carol');
  const [alice, bob, carol] = c.people;
  const key = await alice.model.start([bob.number, carol.number], '');
  const group = alice.chat().group;
  const usernames = ['alice', 'bob', 'carol'];
  const hear = async (people, ringing, more) => {
    const m = { type: 'group-call', call: 'c1', from: alice.number, username: 'alice', group, usernames, ringing: ringing.map((w) => w.number),
      people: people.map((w) => ({ number: w.number, slot: c.people.indexOf(w), muted: false })), ...more };
    for (const w of c.people) w.model.message(structuredClone(m));
    await c.quiet();
  };
  const over = async (reason) => {
    for (const w of c.people) w.model.message({ type: 'group-call', call: 'c1', group: { id: group.id }, over: true, reason });
    await c.quiet();
  };
  alice.answer = { call: { call: 'c1' } };
  await alice.model.dial(key);
  await hear([alice], [bob, carol]);
  assert.equal(alice.model.call.state, 'ringing');
  assert.equal(bob.model.call.state, 'incoming');
  assert.deepEqual(bob.alerts, [['call', alice.number]]);
  await bob.model.answer();
  await hear([alice, bob], [carol], { seconds: 0 });
  assert.equal(alice.model.call.state, 'up');
  assert.equal(bob.model.call.state, 'up');
  assert.equal(bob.calls[0], 'up');
  assert.deepEqual(bob.model.voices().map((p) => p.number), [alice.number]);
  bob.model.message({ type: 'mute', call: 'c1', number: alice.number, muted: true });
  assert.equal(bob.model.voices()[0].muted, true);
  carol.model.hangUp();
  await hear([alice, bob], [], { seconds: 3 });
  assert.equal(carol.model.call, null);
  assert.equal(carol.chat().running.people.length, 2); // and can join after all
  await carol.model.dial(key);
  assert.equal(c.log.at(-1).type, 'join');
  await hear([alice, bob, carol], [], { seconds: 4 });
  assert.equal(carol.model.call.state, 'up');
  bob.model.hangUp();
  await hear([alice, carol], [], { seconds: 5 });
  assert.equal(bob.model.call, null);
  await over('hangup');
  for (const w of c.people) {
    assert.equal(w.model.call, null, w.name);
    assert.equal(w.chat().running, null, w.name);
  }
  assert.equal(alice.texts().filter((t) => t === 'Group call').length, 1);

  // Nobody joins.
  await alice.model.dial(key);
  await hear([alice], [bob, carol]);
  bob.model.over = null;
  await over('no-answer');
  assert.equal(alice.model.call, null);
});

// shares is a group in which alice has sent a file, with couriers that the test
// decides about.
async function shares() {
  const c = await company('alice', 'bob', 'carol', 'dave');
  for (const w of c.people) {
    w.carried = [];
    const carry = (f) => {
      const way = { ...f, stop() { way.stopped = true; } };
      way.done = new Promise((resolve, reject) => Object.assign(way, { resolve, reject }));
      w.carried.push(way);
      return way;
    };
    w.model.courier = { newKeys: () => Promise.resolve({ pub: w.name }), sendFile: carry, receiveFile: carry };
    w.answer = {};
  }
  const [alice, ...rest] = c.people;
  const key = await alice.model.start(rest.map((w) => w.number), 'Lunch');
  await alice.model.sendFile(key, { name: 'menu.pdf', size: 10 });
  await c.quiet();
  const file = () => alice.chat().items.find((i) => i.kind === 'file');
  return { ...c, alice, rest, key, file, stages: () => [...file().people.values()].map((p) => p.stage) };
}

test('a file for a group is offered to each', async () => {
  const c = await shares();
  const { alice, rest: [bob, carol, dave], key, file } = c;
  const [offer] = alice.told.filter((m) => m.type === 'file-offer');
  assert.deepEqual(offer.numbers, [bob.number, carol.number, dave.number]);
  assert.equal(file().state, 'delivered');
  const theirs = bob.chat().items[0];
  assert.deepEqual([theirs.name, theirs.from, theirs.stage], ['menu.pdf', alice.number, 'offered']);

  // Bob is first, and carol waits for him.
  bob.answer['file-accept'] = {};
  carol.answer['file-accept'] = { queued: true };
  await bob.model.acceptFile(key, theirs);
  assert.equal(c.log.at(-1).to, alice.number);
  await carol.model.acceptFile(key, carol.chat().items[0]);
  assert.equal(carol.chat().items[0].stage, 'queued');
  alice.model.message({ type: 'file-accept', from: bob.number, file: offer.file, pub: 'bob' });
  alice.model.message({ type: 'file-go', with: bob.number, file: offer.file, token: 't1' });
  alice.model.message({ type: 'file-accept', from: carol.number, file: offer.file, pub: 'carol', queued: true });
  dave.model.cancelFile(key, dave.chat().items[0]);
  await c.quiet();
  assert.deepEqual(c.stages(), ['moving', 'queued', 'cancelled']);
  assert.equal(alice.carried[0].theirs, 'bob');
  alice.carried[0].resolve();
  await c.quiet();
  assert.deepEqual(c.stages(), ['done', 'queued', 'cancelled']);
  assert.equal(file().stage, 'offered');
  assert.equal(alice.model.busyFiles(key).length, 1);

  alice.model.message({ type: 'file-accept', from: carol.number, file: offer.file, pub: 'carol' });
  alice.model.message({ type: 'file-go', with: carol.number, file: offer.file, token: 't2' });
  carol.model.message({ type: 'file-go', with: alice.number, file: offer.file, token: 't3' });
  assert.equal(carol.chat().items[0].stage, 'moving');
  assert.equal(alice.carried[1].theirs, 'carol');
  alice.carried[1].resolve();
  carol.carried[0].resolve({});
  await c.quiet();
  assert.equal(file().stage, 'done');
  assert.equal(carol.chat().items[0].stage, 'done');
  assert.equal(alice.model.busyFiles(key).length, 0);
  assert.match(alice.model.transcript(key).text, /menu.pdf .*sent to 2 of 3/);
  bob.model.logout(); // or it goes on waiting to begin
});

test('a file ends for whoever is not in the group any more', async () => {
  const c = await shares();
  const { alice, rest: [bob, carol, dave], key, file } = c;
  bob.model.close(key);
  await alice.model.change(key, { others: [dave.number] });
  await c.quiet();
  assert.deepEqual(c.stages(), ['cancelled', 'cancelled', 'offered']);
  assert.equal(carol.chat().items[0].stage, 'cancelled');
  alice.model.cancelFile(key, file());
  await c.quiet();
  assert.equal(file().stage, 'cancelled');
  assert.equal(dave.chat().items[0].stage, 'cancelled');
});

test('a file in a group after the connection was lost', async () => {
  const c = await shares();
  const { alice, rest: [bob, carol], file } = c;
  const id = file().msg;
  alice.model.message({ type: 'file-accept', from: bob.number, file: id, pub: 'bob', queued: true });
  alice.model.message({ type: 'file-accept', from: carol.number, file: id, pub: 'carol', queued: true });
  alice.model.lost();
  c.log.length = 0;
  alice.model.entered({ ...entry, username: 'alice', queued: [{ from: alice.number, to: carol.number, file: id }] });
  await c.quiet();
  assert.deepEqual(c.stages(), ['failed', 'queued', 'offered']);
  const again = c.log.filter((m) => m.type === 'file-offer');
  assert.deepEqual(again.map((m) => [m.numbers, m.known]), [[[c.people[3].number], true]]);
});
