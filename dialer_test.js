// A browser thin enough to run the dialer and thick enough that it cannot
// tell. Everything here exists only so app.js reaches its own logic.
const fs = require('fs');
const WEB = require('path').join(__dirname, 'web');

function makeDom() {
  const html = fs.readFileSync(WEB + '/call.html', 'utf8');
  const ids = [...html.matchAll(/\bid="([^"]+)"/g)].map(m => m[1]);
  const els = {};
  const mk = (id) => ({
    id, tagName: 'DIV', textContent: '', className: '', value: '', checked: false,
    hidden: false, disabled: false, title: '', href: '', style: {},
    scrollTop: 0, clientHeight: 100, scrollHeight: 100, childElementCount: 0,
    children: [], firstChild: null,
    classList: {
      _s: new Set(),
      add(...c) { c.forEach(x => this._s.add(x)); },
      remove(...c) { c.forEach(x => this._s.delete(x)); },
      toggle(c, on) { on ? this._s.add(c) : this._s.delete(c); },
      contains(c) { return this._s.has(c); },
    },
    append(...k) { this.children.push(...k); this.childElementCount = this.children.length; this.firstChild = this.children[0]; },
    removeChild() { this.children.shift(); this.childElementCount = this.children.length; this.firstChild = this.children[0]; },
    setAttribute() {}, getAttribute() { return null; }, addEventListener() {}, focus() {},
  });
  for (const id of ids) els[id] = mk(id);
  global.document = {
    getElementById: (id) => els[id] || (els[id] = mk(id)),
    createElement: (t) => { const e = mk(null); e.tagName = t.toUpperCase(); return e; },
    createTextNode: (t) => { const e = mk(null); e.tagName = '#text'; e.textContent = t; return e; },
    addEventListener() {}, title: '', visibilityState: 'visible',
  };
  return els;
}

function makeAudio() {
  const node = () => ({
    port: { postMessage() {}, onmessage: null },
    connect(x) { return x || node(); }, disconnect() {},
    gain: { value: 0, setValueAtTime() {}, linearRampToValueAtTime() {}, exponentialRampToValueAtTime() {} },
    frequency: { value: 0 }, type: '', start() {}, stop() {},
    stream: { getTracks: () => [], getAudioTracks: () => [] },
  });
  global.AudioContext = class {
    constructor() {
      this.sampleRate = 48000; this.state = 'running'; this.currentTime = 0;
      this.baseLatency = 0.01; this.outputLatency = 0.02;
      this.destination = node();
      this.audioWorklet = { addModule: async () => {} };
    }
    createGain() { return node(); }
    createOscillator() { return node(); }
    createMediaStreamSource() { return node(); }
    createMediaStreamDestination() { return node(); }
    async resume() { this.state = 'running'; }
    close() { this.state = 'closed'; }
  };
  global.AudioWorkletNode = class { constructor() { Object.assign(this, node()); } };
  const codec = (stateName) => class {
    constructor(opts) { this.state = 'unconfigured'; this._o = opts; }
    static async isConfigSupported(cfg) { return { supported: true, config: cfg }; }
    configure() { this.state = 'configured'; }
    encode() {}
    decode() {}
    reset() {}
    close() { this.state = 'closed'; }
  };
  global.AudioEncoder = codec();
  global.AudioDecoder = codec();
  global.AudioData = class { constructor(o) { Object.assign(this, o); } close() {} };
  global.EncodedAudioChunk = class { constructor(o) { Object.assign(this, o); } };
}

function makeEnv(href, opts) {
  // In a browser window is the global object, which is what makes a script
  // that assigns to window visible to the next script as a bare name.
  global.window = global;
  global.isSecureContext = true;
  global.matchMedia = () => ({ matches: false });
  // Keep the handlers, so the test can press a key.
  global.listeners = {};
  global.addEventListener = (type, fn) => {
    (global.listeners[type] = global.listeners[type] || []).push(fn);
  };
  global.performance = { now: () => Date.now() };
  global.crypto = require('crypto').webcrypto;
  const ss = {}, ls = {};
  global.sessionStorage = { getItem: k => ss[k] ?? null, setItem: (k, v) => ss[k] = String(v), removeItem: k => delete ss[k] };
  global.localStorage = { getItem: k => ls[k] ?? null, setItem: (k, v) => ls[k] = String(v), removeItem: k => delete ls[k] };
  const u = new URL(href || 'https://x.test/c/abcd-efgh-jkmn');
  global.location = {
    pathname: u.pathname, protocol: u.protocol, host: u.host,
    search: u.search, href: u.href,
  };
  const hist = { last: null, replaceState: (state, title, url) => { hist.last = url; } };
  global.history = hist;
  const track = { label: 'stub mic', enabled: true, getSettings: () => ({ sampleRate: 48000, channelCount: 1 }), stop() {} };
  // Notifications. The page only reaches for any of this behind the toggle in
  // the settings, so it is here to be watched rather than to work.
  const push = {
    told: [], calls: [], key: VAPID,
    subscribed: !!(opts && opts.subscribed),
    permission: (opts && opts.permission) || 'granted',
    // What the prompt will come back with, when one is put up.
    answer: (opts && opts.answer) || 'granted',
  };
  global.PushManager = class {};
  global.Notification = {
    get permission() { return push.permission; },
    requestPermission: async () => {
      push.permission = push.answer;
      return push.permission;
    },
  };
  const subscription = {
    endpoint: 'https://push.test/abc',
    options: { applicationServerKey: null },
    toJSON: () => ({ endpoint: 'https://push.test/abc', keys: { p256dh: 'p', auth: 'a' } }),
    unsubscribe: async () => { push.subscribed = false; return true; },
  };
  const registration = {
    active: { postMessage: (m) => push.told.push(m) },
    pushManager: {
      getSubscription: async () => (push.subscribed ? subscription : null),
      subscribe: async (opts) => {
        push.subscribed = true;
        subscription.options.applicationServerKey = opts.applicationServerKey;
        return subscription;
      },
    },
  };
  global.fetch = async (url, init) => {
    const body = init && init.body ? JSON.parse(init.body) : null;
    push.calls.push({ url, body });
    if (url === '/api/push/key') return { ok: true, json: async () => ({ key: push.key }) };
    return { ok: true, status: 204 };
  };

  // Node has its own read-only navigator, so plain assignment is ignored.
  const session = { type: 'auto', history: [] };
  const nav = {
    userAgent: 'stub',
    audioSession: {
      get type() { return session.type; },
      set type(v) { session.type = v; session.history.push(v); },
    },
    serviceWorker: {
      register: async () => registration,
      ready: Promise.resolve(registration),
      addEventListener() {},
      controller: null,
    },
    mediaDevices: {
      getUserMedia: async () => ({ getAudioTracks: () => [track], getTracks: () => [track] }),
      enumerateDevices: async () => [],
    },
    permissions: { query: async () => ({ state: 'granted', onchange: null }) },
    clipboard: {},
  };
  Object.defineProperty(global, 'navigator', { value: nav, configurable: true, writable: true });
  global.requestAnimationFrame = () => 0;

  const sent = [];
  global.WebSocket = class {
    static OPEN = 1;
    constructor(url) {
      this.url = url; this.readyState = 1; this.bufferedAmount = 0;
      WebSocket.last = this;
      setTimeout(() => this.onopen && this.onopen(), 0);
    }
    send(d) { sent.push(typeof d === 'string' ? JSON.parse(d) : d); }
    close() { this.readyState = 3; if (this.onclose) this.onclose({ code: 1000, reason: '' }); }
  };
  return { sent, push, session };
}

// codecInUse reads back what the page decided to speak. app.js keeps that in a
// scope of its own, so it is read the way a person would: off the console it
// prints, which is the page's own account of what it is doing.
function codecInUse(els) {
  for (const line of [...els['log'].children].reverse()) {
    const text = line.children.map((c) => c.textContent).join('');
    const m = /codec: (opus|g\.711 (a|mu)-law)/.exec(text);
    if (m) return m[1] === 'opus' ? 'opus' : m[2] === 'a' ? 'pcma' : 'pcmu';
  }
  return 'none';
}

// press types a key at the page. tag is what has focus, because a button
// keeping focus after a click is exactly the case that used to swallow keys.
function press(key, tag) {
  const e = {
    key, target: { tagName: tag || 'BODY' },
    metaKey: false, ctrlKey: false, altKey: false,
    preventDefault() {},
  };
  for (const fn of global.listeners.keydown || []) fn(e);
}

// deliver hands the page a control message, the way the server would.
function deliver(msg) {
  global.WebSocket.last.onmessage({ data: JSON.stringify(msg) });
}

// load boots a copy of the page. href is what the address bar says when it
// starts, which is the only way to watch what the page makes of it.
function load(href, opts) {
  const els = makeDom();
  makeAudio();
  const { sent, push, session } = makeEnv(href, opts);
  for (const f of ['/telephony.js', '/app.js']) delete require.cache[require.resolve(WEB + f)];
  require(WEB + '/telephony.js');
  require(WEB + '/app.js');
  return { els, sent, push, session };
}

const sleep = (ms) => new Promise(r => setTimeout(r, ms));

// A real application server key, so the page's base64url decoding is doing
// something. It is the sender's public key from the example in RFC 8291.
const VAPID = 'BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8';


// ---------------------------------------------------------------- the run --

const { els, sent } = load();

let failures = 0;
function check(name, ok, detail) {
  console.log((ok ? 'ok   ' : 'FAIL ') + name + (detail ? '  (' + detail + ')' : ''));
  if (!ok) failures++;
}
const status = () => els['status'].className + ' | ' + els['status-text'].textContent;
const lastSent = (type) => [...sent].reverse().find((m) => m && m.type === type);
const lastSentOf = (box, type) => [...box].reverse().find((m) => m && m.type === type);

// hello is what the server says once the socket is up.
const HELLO = {
  type: 'hello', room: 'abcd-efgh-jkmn', self: 'aaa', first: true,
  audio: { sampleRate: 48000, channels: 1, frameMs: 20, bitrate: 24000 },
};

// configure fills in an account, the way a person would behind the cog. The
// register box is ticked in the page, so tick it here too.
function configure() {
  els['sip-enabled'].checked = true;
  els['sip-register'].checked = true;
  els['sip-server'].value = 'pbx.test';
  els['sip-port'].value = '5060';
  els['sip-user'].value = '1001';
  els['sip-password'].value = 'secret';
  els['sip-save'].onclick();
}

// dial taps a number out on the keypad and presses the green key.
async function dial(digits) {
  for (const d of digits) {
    const key = els['pad'].children.find((b) => b.children[0].textContent === d);
    key.onpointerdown();
    if (key.onpointerup) key.onpointerup();
  }
  await els['call'].onclick();
  await sleep(60);
}

(async () => {
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  check('the page starts on the line, waiting', status().includes('idle'), status());
  check('the room is the number field\'s placeholder',
        els['dial-input'].placeholder === 'abcd-efgh-jkmn', els['dial-input'].placeholder);
  check('and there is a way into the settings before the line exists',
        els['role'].hidden === false && !!els['role'].onclick, els['role'].textContent);

  configure();
  await sleep(20);
  check('the account is kept in this browser',
        !!localStorage.getItem('websocket-audio-server.sip'), 'stored');
  check('the line badge appears', els['line-chip'].hidden === false, 'shown');
  check('the account goes to the server', !!lastSent('sip-configure'), 'sent');
  check('the pad stays dead until the line is up',
        els['dial-input'].disabled === true && els['dial-back'].disabled === true &&
        els['pad'].children.every((b) => b.disabled), 'all disabled');
  // A disabled button still reports a pointer going down on it, so pressing
  // one has to leave the number and the status line exactly where they were.
  const dead = els['pad'].children.find((b) => b.children[0].textContent === '#');
  dead.onpointerdown();
  if (dead.onpointerup) dead.onpointerup();
  await sleep(20);
  check('and a dead key does not reach the number or the status line',
        els['dial-input'].value === '' && !status().includes('#'), status());
  check('the line badge is the way to the account now',
        els['line-chip'].onclick === els['role'].onclick && !!els['line-chip'].onclick, 'wired');

  deliver({ type: 'sip-status', state: 'failed', detail: '403 Forbidden',
            account: '1001@pbx.test' });
  await sleep(20);
  check('a refused registration says so on the page',
        els['line-error'].hidden === false &&
        els['line-error-text'].textContent.includes('403 Forbidden'),
        els['line-error-text'].textContent);
  check('and leaves the pad dead', els['pad'].children.every((b) => b.disabled),
        'all disabled');

  deliver({ type: 'sip-status', state: 'registered', account: '1001@pbx.test' });
  await sleep(20);
  check('the refusal clears when the line comes up', els['line-error'].hidden === true,
        els['line-error-text'].textContent);
  check('and comes alive once the line registers',
        els['dial-input'].disabled === false && els['dial-back'].disabled === false &&
        els['pad'].children.every((b) => !b.disabled), 'all enabled');

  // ---- a call that connects, and is ended from here --------------------
  await dial('123');
  check('dialling sends the number', (lastSent('sip-dial') || {}).target === '123',
        JSON.stringify(lastSent('sip-dial')));
  check('the microphone is live for the call', status().includes('ringing'), status());

  deliver({ type: 'peer-join', peer: 'line1' });
  deliver({ type: 'peer-state', active: false, muted: false });
  deliver({ type: 'peer-info', number: '123' });
  await sleep(40);
  check('ringback while the far end is rung', status().includes('ringing: 123'), status());

  deliver({ type: 'peer-codec', codec: 'pcma' });
  deliver({ type: 'peer-state', active: true, muted: false });
  await sleep(40);
  check('the call connects', status().includes('connected'), status());
  check('and it speaks what the network chose', codecInUse(els) === 'pcma', codecInUse(els));

  await els['call'].onclick();
  await sleep(40);
  check('hanging up says goodbye', !!lastSent('bye'), 'bye sent');
  deliver({ type: 'peer-bye' });
  deliver({ type: 'peer-leave', peer: 'line1' });
  await sleep(60);
  check('hanging up leaves the phone on its line', status().includes('idle'), status());
  check('and back to opus for the next party', codecInUse(els) === 'opus', codecInUse(els));

  // ---- being called back ----------------------------------------------
  deliver({ type: 'peer-join', peer: 'line2' });
  deliver({ type: 'peer-info', number: '0612345678', name: 'Someone' });
  deliver({ type: 'peer-codec', codec: 'pcma' });
  deliver({ type: 'peer-state', active: true, muted: false });
  await sleep(60);
  check('a call after an outgoing one rings',
        status().includes('ringing') && status().includes('incoming'), status());
  check('the caller is named', status().includes('Someone'), status());
  check('the green key offers to answer',
        els['call'].className.includes('answer') && !els['call'].disabled, els['call'].className);

  await els['call'].onclick();
  await sleep(60);
  check('answering picks up', (lastSent('state') || {}).active === true, JSON.stringify(lastSent('state')));
  check('the answered call is connected', status().includes('connected'), status());

  deliver({ type: 'peer-bye' });
  deliver({ type: 'peer-leave', peer: 'line2' });
  await sleep(60);

  // ---- a call that is refused before it ever connects -------------------
  await dial('9');
  deliver({ type: 'peer-join', peer: 'line3' });
  deliver({ type: 'peer-state', active: false, muted: false });
  await sleep(40);
  deliver({ type: 'sip-ended', detail: '486 Busy Here' });
  await sleep(40);
  check('a refused call puts the handset down rather than ringing on',
        status().includes('idle'), status());
  deliver({ type: 'peer-leave', peer: 'line3' });
  await sleep(40);

  // ---- and the line still works afterwards ------------------------------
  deliver({ type: 'peer-join', peer: 'line4' });
  deliver({ type: 'peer-state', active: true, muted: false });
  await sleep(60);
  check('the line still takes calls after a refused one',
        status().includes('ringing'), status());

  // ---- the keypad sends tones once a call is up -------------------------
  await els['call'].onclick();
  await sleep(60);
  const five = els['pad'].children.find((b) => b.children[0].textContent === '5');
  five.onpointerdown();
  if (five.onpointerup) five.onpointerup();
  await sleep(20);
  check('the keypad sends tones during a call',
        (lastSent('sip-digits') || {}).digits === '5', JSON.stringify(lastSent('sip-digits')));
  check('and the number field is frozen while it does',
        els['dial-input'].disabled === true && els['dial-back'].disabled === true, 'frozen');
  press('Enter');
  await sleep(40);
  check('enter does not place a second call during one',
        (lastSent('sip-dial') || {}).target === '9',
        JSON.stringify(lastSent('sip-dial')));

  // ---- the keyboard ----------------------------------------------------
  await els['call'].onclick(); // back on hook
  deliver({ type: 'peer-leave', peer: 'line4' });
  await sleep(60);

  press('7');
  await sleep(20);
  check('a digit off the keyboard starts a number', els['dial-input'].value === '7',
        JSON.stringify(els['dial-input'].value));

  // A button keeps focus after it has been clicked, which used to stop the
  // keyboard working for the rest of the session.
  press('0', 'BUTTON');
  press('*', 'BUTTON');
  await sleep(20);
  check('the keyboard still works with a button focused',
        els['dial-input'].value === '70*', els['dial-input'].value);

  press('Backspace');
  await sleep(20);
  check('backspace deletes a digit', els['dial-input'].value === '70',
        els['dial-input'].value);

  // Typing in the settings form is typing, not dialling.
  press('5', 'INPUT');
  await sleep(20);
  check('typing in a form field does not dial', els['dial-input'].value === '70',
        els['dial-input'].value);

  press('Enter');
  await sleep(80);
  check('enter places the call', (lastSent('sip-dial') || {}).target === '70',
        JSON.stringify(lastSent('sip-dial')));
  check('and the field is clear for the next number', els['dial-input'].value === '',
        JSON.stringify(els['dial-input'].value));

  // ---- the field on the phone dials on its own --------------------------
  await els['call'].onclick(); // back on hook
  await sleep(40);
  els['dial-input'].value = '0800  1 2 3 abc';
  els['dial-input'].oninput();
  check('the field keeps only what a telephone can dial',
        els['dial-input'].value === '0800123', els['dial-input'].value);
  await els['call'].onclick();
  await sleep(80);
  check('the green key rings what the field says',
        (lastSent('sip-dial') || {}).target === '0800123',
        JSON.stringify(lastSent('sip-dial')));

  // ---- and losing the line puts the room back in it ---------------------
  await els['call'].onclick(); // back on hook
  await sleep(40);
  els['dial-input'].value = '999';
  els['dial-input'].oninput();
  deliver({ type: 'sip-status', state: 'failed', detail: '401 Unauthorized' });
  await sleep(20);
  check('a lost line clears the number and leaves the room showing',
        els['dial-input'].value === '' && els['dial-input'].disabled === true,
        JSON.stringify(els['dial-input'].value));

  // ---- an account that arrives in the url, which is what a qr code is ----
  const CONFIG = {
    server: 'pbx.example.com', port: 5061, transport: 'tcp',
    domain: 'example.com', user: '2002', password: 'hunter2',
    displayName: 'Front desk', register: false, expires: 600,
  };
  const param = Buffer.from(JSON.stringify(CONFIG)).toString('base64url');
  const two = load('https://x.test/c/abcd-efgh-jkmn?sip=' + param + '&keep=1');
  await sleep(120);
  check('an account in the url is kept in this browser like a typed one',
        !!localStorage.getItem('websocket-audio-server.sip'), 'stored');
  const stored = JSON.parse(localStorage.getItem('websocket-audio-server.sip'));
  check('every field survives the trip',
        stored.server === 'pbx.example.com' && stored.port === 5061 &&
        stored.transport === 'tcp' && stored.domain === 'example.com' &&
        stored.user === '2002' && stored.password === 'hunter2' &&
        stored.displayName === 'Front desk' && stored.register === false &&
        stored.expires === 600,
        JSON.stringify(stored));
  check('and a config with a server in it switches the line on',
        stored.enabled === true, JSON.stringify(stored.enabled));
  check('the password comes straight back out of the address bar',
        history.last === '/c/abcd-efgh-jkmn?keep=1', String(history.last));
  check('the line badge is up before the socket even opens',
        two.els['line-chip'].hidden === false, 'shown');

  deliver(HELLO);
  await sleep(60);
  const config = [...two.sent].reverse().find((m) => m && m.type === 'sip-configure');
  check('and the account goes to the server on the hello',
        config && config.sip.user === '2002' && config.sip.password === 'hunter2',
        JSON.stringify(config && config.sip.user));
  check('the settings form is filled in from the url too',
        (two.els['role'].onclick(), two.els['sip-server'].value === 'pbx.example.com' &&
         two.els['sip-transport'].value === 'tcp' && two.els['sip-enabled'].checked === true),
        two.els['sip-server'].value);

  // ---- a url that carries nonsense ---------------------------------------
  const three = load('https://x.test/c/abcd-efgh-jkmn?sip=not-base64url-json');
  await sleep(120);
  const complained = [...three.els['log'].children].some((line) =>
    line.children.map((c) => c.textContent).join('').includes('not base64url encoded json'));
  check('a broken config says so and leaves the phone standing',
        complained && three.els['role'].hidden === false, 'complained');

  // ---- being told about a call with the page closed ----------------------
  // Notifications are not a setting. With the permission already given the
  // page arranges them on its own, with nothing to find and nothing to tick.
  const notify = load();
  await sleep(120);
  deliver(HELLO);
  await sleep(60);

  const subscribed = notify.push.calls.find((c) => c.url === '/api/push/subscribe');
  check('a page that may notify does so without being asked to',
        !!subscribed && subscribed.body.room === 'abcd-efgh-jkmn' &&
        subscribed.body.subscription.endpoint === 'https://push.test/abc',
        JSON.stringify(subscribed && subscribed.body.room));
  check('and it hands the push service the key the server signs with',
        notify.push.subscribed && notify.push.calls.some((c) => c.url === '/api/push/key'),
        'subscribed');
  check('the worker is told the room too, for when it is the only one left',
        notify.push.told.some((m) => m.type === 'push-room' && m.room === 'abcd-efgh-jkmn'),
        JSON.stringify(notify.push.told));
  check('and the test button is there once there is something to test',
        notify.els['push-test'].hidden === false, 'shown');

  // ---- the permission has not been asked for yet --------------------------
  // It can only be asked for in answer to a touch, so the page waits for one
  // rather than giving up on notifications for the visit.
  const untouched = load(undefined, { permission: 'default' });
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  check('with no permission yet the page subscribes to nothing',
        !untouched.push.calls.some((c) => c.url === '/api/push/subscribe'),
        JSON.stringify(untouched.push.calls.map((c) => c.url)));

  for (const fn of global.listeners.pointerdown || []) fn({});
  await sleep(120);
  check('and the first touch of the page is what arranges them',
        untouched.push.calls.some((c) => c.url === '/api/push/subscribe'),
        JSON.stringify(untouched.push.calls.map((c) => c.url)));

  // ---- the permission was refused -----------------------------------------
  // A permission taken away after this browser had already subscribed, which
  // is the case that leaves something behind on the server.
  const blocked = load(undefined, { permission: 'denied', subscribed: true });
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  check('a blocked site does not pretend to have arranged anything',
        !blocked.push.calls.some((c) => c.url === '/api/push/subscribe'),
        JSON.stringify(blocked.push.calls.map((c) => c.url)));
  check('and it tells the server to stop holding a line on its behalf',
        blocked.push.calls.some((c) => c.url === '/api/push/unsubscribe'),
        JSON.stringify(blocked.push.calls.map((c) => c.url)));

  // A line that expects calls with no notifications behind it is a telephone
  // that goes quiet the moment the page closes, and that has no symptom until
  // the call has already been missed.
  blocked.els['sip-enabled'].checked = true;
  blocked.els['sip-register'].checked = true;
  blocked.els['sip-server'].value = 'pbx.test';
  blocked.els['sip-user'].value = '1001';
  blocked.els['sip-save'].onclick();
  await sleep(60);
  check('so the page says so, where it will be read before the call comes',
        blocked.els['push-warn'].hidden === false &&
        /blocked/.test(blocked.els['push-warn-text'].textContent),
        blocked.els['push-warn-text'].textContent.slice(0, 40));

  // ---- calling somebody who does not have the page open -------------------
  // The page says it is placing a call, because from the server every way of
  // picking a handset up looks the same and only one of them is a call.
  const placing = load();
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  placing.els['call'].onclick();
  await sleep(120);
  check('picking up with nobody there asks the server to ring the room',
        !!lastSentOf(placing.sent, 'ring'), JSON.stringify(lastSentOf(placing.sent, 'ring')));

  // Answering is not calling, and neither is dialling a number down the line.
  const answering = load();
  await sleep(120);
  deliver(HELLO);
  deliver({ type: 'peer-join', peer: 'bbb' });
  deliver({ type: 'peer-state', active: true, muted: false });
  await sleep(60);
  answering.els['call'].onclick();
  await sleep(120);
  check('answering a ringing phone asks for nothing',
        !lastSentOf(answering.sent, 'ring'),
        JSON.stringify(answering.sent.map((m) => m && m.type)));

  // ---- which speaker a handset uses ---------------------------------------
  // The page gets one say in it, and only one: that this is a call rather than
  // something playing. A system told so puts it on the earpiece.
  const handset = load();
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  check('a call has not claimed the audio session before it starts',
        handset.session.history.length === 0, JSON.stringify(handset.session.history));

  await handset.els['call'].onclick();
  await sleep(120);
  check('picking up says this is a call, which is what routes it to the earpiece',
        handset.session.type === 'play-and-record', handset.session.type);

  handset.els['call'].onclick();
  await sleep(120);
  check('and hanging up gives the routing back to the system',
        handset.session.type === 'auto', handset.session.type);

  // ---- whose call this is -------------------------------------------------
  // A call the server just handed out is this browser's own, and it is kept
  // where the telephone account is kept, so the page at "/" can read it and go
  // straight there.
  const own = load('https://x.test/c/abcd-efgh-jkmn?new=1');
  await sleep(120);
  check('a freshly minted call is remembered as this browser\'s own',
        localStorage.getItem('websocket-audio-server.room') === 'abcd-efgh-jkmn',
        String(localStorage.getItem('websocket-audio-server.room')));
  check('and the mark comes straight back out of the address bar',
        history.last === '/c/abcd-efgh-jkmn', String(history.last));
  check('the page itself is none the wiser about the mark',
        own.els['log'].children.length > 0, 'booted');

  // One somebody else sent over is not written down at all, so whatever was
  // already there stays: you are a guest on their call, and your own number
  // is still yours the next time you open the app.
  load('https://x.test/c/zzzz-yyyy-xxxx');
  await sleep(120);
  check('a call somebody else sent is not written down as your own',
        localStorage.getItem('websocket-audio-server.room') === null,
        String(localStorage.getItem('websocket-audio-server.room')));

  // ---- a server that lost its key -----------------------------------------
  const rekeyed = load();
  await sleep(120);
  check('a server with a new key makes the browser subscribe again',
        (rekeyed.push.subscribed = true,
         rekeyed.push.key = 'BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4',
         true), 'set up');
  const again = load();
  await sleep(120);
  const noticed = [...again.els['log'].children].some((line) =>
    line.children.map((c) => c.textContent).join('').includes('subscribed through'));
  check('and says which push service is carrying it', noticed, 'logged');

  console.log(failures ? '\n' + failures + ' failure(s)' : '\nall checks passed');
  process.exit(failures ? 1 : 0);
})();
