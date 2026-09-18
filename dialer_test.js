// A browser thin enough to run the telephone and thick enough that it cannot
// tell. Everything here exists only so app.js reaches its own logic.
const fs = require('fs');
const WEB = require('path').join(__dirname, 'web');
const html = fs.readFileSync(WEB + '/index.html', 'utf8');

function makeDom() {
  const ids = [...html.matchAll(/\bid="([^"]+)"/g)].map(m => m[1]);
  const els = {};
  const mk = (id) => {
    const el = {
      id, tagName: 'DIV', className: '', value: '', checked: false,
      hidden: false, disabled: false, title: '', href: '', style: {},
      placeholder: '', scrollTop: 0, clientHeight: 100, scrollHeight: 100,
      childElementCount: 0, children: [], firstChild: null,
      classList: {
        _s: new Set(),
        add(...c) { c.forEach(x => this._s.add(x)); },
        remove(...c) { c.forEach(x => this._s.delete(x)); },
        toggle(c, on) { on ? this._s.add(c) : this._s.delete(c); },
        contains(c) { return this._s.has(c); },
      },
      append(...k) {
        this.children.push(...k);
        this.childElementCount = this.children.length;
        this.firstChild = this.children[0];
      },
      removeChild() {
        this.children.shift();
        this.childElementCount = this.children.length;
        this.firstChild = this.children[0];
      },
      setAttribute() {}, getAttribute() { return null; }, addEventListener() {},
      focus() {}, setSelectionRange() {},
    };
    // Writing textContent replaces everything inside, which is how the page
    // empties a list before filling it again. Reading it gives that text plus
    // whatever was appended afterwards, the way a real node does: setting it
    // leaves a text node behind, and appending adds after that one.
    let text = '';
    Object.defineProperty(el, 'textContent', {
      get() {
        return text + el.children.map((c) => c.textContent).join('');
      },
      set(v) {
        text = String(v);
        el.children = [];
        el.childElementCount = 0;
        el.firstChild = null;
      },
    });
    return el;
  };
  for (const id of ids) els[id] = mk(id);
  global.document = {
    getElementById: (id) => els[id] || (els[id] = mk(id)),
    createElement: (t) => { const e = mk(null); e.tagName = t.toUpperCase(); return e; },
    createTextNode: (t) => { const e = mk(null); e.tagName = '#text'; e.textContent = t; return e; },
    addEventListener() {}, title: '', visibilityState: 'visible',
  };
  return els;
}

function makeAudio(opts) {
  const node = () => ({
    port: { postMessage() {}, onmessage: null },
    connect(x) { return x || node(); }, disconnect() {},
    gain: { value: 0, setValueAtTime() {}, linearRampToValueAtTime() {}, exponentialRampToValueAtTime() {} },
    frequency: { value: 0 }, type: '', start() {}, stop() {},
    stream: { getTracks: () => [], getAudioTracks: () => [] },
  });
  // A page nobody has touched gets a suspended context whose resume() never
  // settles, which is what a browser actually does before the first gesture.
  const untouched = !!(opts && opts.untouched);
  global.AudioContext = class {
    constructor() {
      this.sampleRate = 48000;
      this.state = untouched ? 'suspended' : 'running';
      this.currentTime = 0;
      this.baseLatency = 0.01; this.outputLatency = 0.02;
      this.destination = node();
      this.audioWorklet = { addModule: async () => {} };
    }
    createGain() { return node(); }
    createOscillator() { return node(); }
    createMediaStreamSource() { return node(); }
    createMediaStreamDestination() { return node(); }
    resume() {
      if (untouched) return new Promise(() => {}); // waits for a click, for ever
      this.state = 'running';
      return Promise.resolve();
    }
    close() { this.state = 'closed'; }
  };
  // The playback worklet is a real one in the browser; here it is a place to
  // catch what the page decided to play, in the order it decided to play it.
  const played = [];
  global.AudioWorkletNode = class {
    constructor(ctx, name) {
      Object.assign(this, node());
      if (name === 'playback-processor') {
        this.port = { postMessage: (m) => { played.push(m); }, onmessage: null };
      }
    }
  };
  const codec = () => class {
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
  return { played };
}

function makeEnv(opts) {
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
  const ls = (opts && opts.storage) || {};
  global.localStorage = {
    getItem: k => ls[k] ?? null,
    setItem: (k, v) => ls[k] = String(v),
    removeItem: k => delete ls[k],
  };
  // The log only exists with debug=1, and the tests read the log.
  const search = (opts && opts.search !== undefined) ? opts.search : '?debug=1';
  global.location = {
    protocol: 'https:', host: 'x.test', pathname: '/', search,
    hash: (opts && opts.hash) || '',
    href: 'https://x.test/' + search,
  };
  global.history = {
    replaceState(state, title, url) {
      global.location.hash = '';
      global.location.href = 'https://x.test' + url;
    },
  };
  const track = {
    label: 'stub mic', enabled: true,
    getSettings: () => ({ sampleRate: 48000, channelCount: 1 }), stop() {},
  };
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
    update: async () => {},
    pushManager: {
      getSubscription: async () => (push.subscribed ? subscription : null),
      subscribe: async (o) => {
        push.subscribed = true;
        subscription.options.applicationServerKey = o.applicationServerKey;
        return subscription;
      },
    },
  };
  global.fetch = async (url, init) => {
    const body = init && init.body ? JSON.parse(init.body) : null;
    push.calls.push({ url, body });
    if (url === '/api/push/key') return { ok: true, json: async () => ({ key: push.key }) };
    if (url === '/api/version') return { ok: true, json: async () => ({ build: 'stub', push: true }) };
    return { ok: true, status: 204, json: async () => ({ tried: [] }) };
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
    close(code) {
      this.readyState = 3;
      if (this.onclose) this.onclose({ code: code || 1000, reason: '' });
    }
  };
  return { sent, push, session, storage: ls };
}

// codecInUse reads back what the page decided to speak. app.js keeps that in a
// scope of its own, so it is read the way a person would: off the console it
// prints, which is the page's own account of what it is doing.
function codecInUse(els) {
  for (const line of [...els['debug'].children].reverse()) {
    const m = /codec: (opus|g\.711 (a|mu)-law)/.exec(line.textContent);
    if (m) return m[1] === 'opus' ? 'opus' : m[2] === 'a' ? 'pcma' : 'pcmu';
  }
  return 'none';
}

// openRow taps the body of an account row, which is what opens its line. The
// switch beside it is a control of its own and must not open anything.
function openRow(els, i) {
  els['account-list'].children[i].children[1].onclick();
}

// rowSwitch is the switch on an account row, or undefined where there is none.
function rowSwitch(els, i) {
  return els['account-list'].children[i].children[2];
}

function logged(els, text) {
  return [...els['debug'].children].some((line) => line.textContent.includes(text));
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

// deliverAudio hands the page one audio frame: the codec byte, the sequence
// number, and a payload. A-law silence is 0xd5, and twenty milliseconds of it
// is 160 bytes.
function deliverAudio(seq, kind = 0x03, payload = new Uint8Array(160).fill(0xd5)) {
  const buf = new ArrayBuffer(5 + payload.byteLength);
  const view = new DataView(buf);
  view.setUint8(0, kind);
  view.setUint32(1, seq >>> 0);
  new Uint8Array(buf, 5).set(payload);
  global.WebSocket.last.onmessage({ data: buf });
}

// load boots a copy of the page.
function load(opts) {
  const els = makeDom();
  const heard = makeAudio(opts);
  const env = makeEnv(opts);
  for (const f of ['/telephony.js', '/app.js']) delete require.cache[require.resolve(WEB + f)];
  require(WEB + '/telephony.js');
  require(WEB + '/app.js');
  return { els, ...env, ...heard };
}

const sleep = (ms) => new Promise(r => setTimeout(r, ms));

// A real application server key, so the page's base64url decoding is doing
// something. It is the sender's public key from the example in RFC 8291.
const VAPID = 'BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8';

// The accounts as somebody would type them, and as the server reports them
// back once it has read and registered them.
const DESK = '"Front desk" <sip:1001:secret@pbx.test>';
const MOBILE = '"Mobile" <sip:1002:secret@pbx.test>;regint=0';

const account = (id, name, state, extra) => ({
  id, line: Number(id) + 1, name, address: 'sip:100' + (Number(id) + 1) + '@pbx.test',
  server: 'pbx.test:5060 UDP', state, config: DESK, ...extra,
});

const HELLO = {
  type: 'hello', maxAccounts: 10, push: true,
  audio: { sampleRate: 48000, channels: 1, frameMs: 20, bitrate: 16000 },
};

const status2 = (p) => p.els['status'].className + ' | ' + p.els['status-text'].textContent;

let failures = 0;
function check(name, ok, detail) {
  console.log((ok ? 'ok   ' : 'FAIL ') + name + (detail ? '  (' + detail + ')' : ''));
  if (!ok) failures++;
}

(async () => {
  const { els, sent, storage } = load();
  const status = () => els['status'].className + ' | ' + els['status-text'].textContent;
  const lastSent = (type) => [...sent].reverse().find((m) => m && m.type === type);
  const lastSentOf = (box, type) => [...box].reverse().find((m) => m && m.type === type);
  const key = (d) => els['pad'].children.find((b) => b.children[0].textContent === d);
  const tap = (d) => { const k = key(d); k.onpointerdown(); if (k.onpointerup) k.onpointerup(); };

  await sleep(120);
  deliver(HELLO);
  await sleep(60);

  // ---- how it starts ------------------------------------------------------
  check('the telephone opens on its accounts', els['gate'].hidden === false, 'shown');
  check('and says there are none yet', els['account-empty'].hidden === false,
        els['gate-lead'].textContent);
  check('the empty configuration still goes to the server',
        !!lastSent('accounts') && lastSent('accounts').config === '',
        JSON.stringify(lastSent('accounts')));
  check('the keypad is dead until there is a line',
        els['pad'].children.every((b) => b.disabled) && els['number'].disabled === true,
        'all disabled');

  // Nothing about which telephone this is belongs on the screen.
  const phoneId = storage['websip-server.phone'];
  check('this telephone has an id of its own', /^[0-9a-f]{32}$/.test(phoneId || ''),
        String(phoneId));
  check('and it is nowhere on the screen',
        !logged(els, phoneId) && !els['status-text'].textContent.includes(phoneId) &&
        !els['number'].placeholder.includes(phoneId), 'not shown');
  check('nor is the connection, which has no id anybody could read',
        !logged(els, 'room') && !logged(els, phoneId), 'no ids in the log');

  // ---- typing an account in ----------------------------------------------
  // With nothing configured the empty state is the only way in, which is the
  // whole reason it is a button.
  els['account-empty'].onclick();
  check('the editor opens on what is stored', els['editor'].hidden === false &&
        els['config'].value === '', JSON.stringify(els['config'].value));

  els['config'].value = DESK;
  els['config-save'].onclick();
  await sleep(20);
  check('saving keeps the accounts in this browser',
        storage['websip-server.accounts'] === DESK,
        JSON.stringify(storage['websip-server.accounts']));
  check('and hands them to the server, which is the only thing that can register',
        lastSent('accounts').config === DESK, JSON.stringify(lastSent('accounts')));
  check('the editor closes on save', els['editor'].hidden === true, 'closed');

  // ---- registering --------------------------------------------------------
  deliver({ type: 'accounts', list: [account('0', 'Front desk', 'registering')] });
  await sleep(20);
  check('an account being registered is amber',
        els['lines-chip'].className.includes('work') &&
        els['account-list'].children[0].className.includes('work'),
        els['account-list'].children[0].className);
  check('and it cannot be dialled from yet',
        els['pad'].children.every((b) => b.disabled), 'all disabled');

  deliver({ type: 'accounts', list: [
    account('0', 'Front desk', 'failed', { detail: '403 Forbidden' }),
  ] });
  await sleep(20);
  check('a refused account is red',
        els['lines-chip'].className.includes('bad') &&
        els['account-list'].children[0].className.includes('bad'),
        els['account-list'].children[0].className);
  check('and what the registrar said is on the page, not in a tooltip',
        els['line-error'].hidden === false &&
        els['line-error-text'].textContent.includes('403 Forbidden'),
        els['line-error-text'].textContent);

  deliver({ type: 'accounts', list: [account('0', 'Front desk', 'registered')] });
  await sleep(20);
  check('a registered account is green',
        els['lines-chip'].className.includes('on') &&
        els['account-list'].children[0].className.includes('on'),
        els['account-list'].children[0].className);
  check('the refusal clears with it', els['line-error'].hidden === true, 'cleared');
  check('and the keypad comes alive',
        els['pad'].children.every((b) => !b.disabled) && els['number'].disabled === false,
        'all enabled');
  check('with one line there is nothing to pick, so no picker',
        els['account-pick'].hidden === true &&
        els['account-pick'].children.length === 1,
        els['account-pick'].children.map((o) => o.textContent).join(','));

  // ---- the sip log --------------------------------------------------------
  deliver({ type: 'sip', lines: [
    { seq: 1, at: Date.now(), account: 'Front desk', dir: 'tx', text: 'REGISTER sip:pbx.test SIP/2.0' },
    { seq: 2, at: Date.now(), account: 'Front desk', dir: 'rx', text: 'SIP/2.0 200 OK' },
  ] });
  await sleep(20);
  check('every sip message goes in the one log, tagged with the account it is from',
        logged(els, 'sip \u2192 Front desk') && logged(els, 'REGISTER sip:pbx.test') &&
        logged(els, 'sip \u2190 Front desk') && logged(els, '200 OK'),
        'both directions');
  check('in the order they happened, alongside everything else',
        [...els['debug'].children].map((l) => l.textContent).join('|')
          .indexOf('REGISTER sip:pbx.test') <
        [...els['debug'].children].map((l) => l.textContent).join('|').indexOf('200 OK'),
        'ordered');

  openRow(els, 0);
  await sleep(20);
  check('tapping an account opens the line it was read from',
        els['editor'].hidden === false && els['config'].value === DESK,
        JSON.stringify(els['config'].value));
  check('and there is no log window anywhere on the page',
        !html.includes('id="siplog"') && !html.includes('class="console"'),
        'no panes');
  els['editor-x'].onclick();

  // ---- placing a call -----------------------------------------------------
  els['gate-ok'].onclick();
  await sleep(20);
  check('the opening screen steps out of the way', els['gate'].hidden === true, 'closed');

  tap('1'); tap('2'); tap('3');
  check('the keypad types a number', els['number'].value === '123', els['number'].value);
  await els['call'].onclick();
  await sleep(60);
  check('the green key dials it from the account that is up',
        (lastSent('dial') || {}).target === '123' && lastSent('dial').account === '0',
        JSON.stringify(lastSent('dial')));
  check('and the field is clear for the next number', els['number'].value === '',
        JSON.stringify(els['number'].value));

  deliver({ type: 'call', state: 'calling', account: '0', label: 'Front desk', number: '123' });
  await sleep(20);
  check('the page follows the call the server is placing',
        status().includes('ringing') && status().includes('calling 123'), status());

  deliver({ type: 'call', state: 'ringing', account: '0', label: 'Front desk', number: '123' });
  await sleep(20);
  check('and says when the far end is ringing', status().includes('ringing 123'), status());

  deliver({ type: 'call', state: 'up', account: '0', label: 'Front desk',
            number: '123', codec: 'pcma' });
  await sleep(40);
  check('the call connects', status().includes('connected'), status());
  check('and this end speaks whatever the network chose, since nothing transcodes',
        codecInUse(els) === 'pcma', codecInUse(els));

  tap('5');
  await sleep(20);
  check('the keypad sends tones once a call is up',
        (lastSent('digits') || {}).digits === '5', JSON.stringify(lastSent('digits')));
  check('and the number field is frozen while it does',
        els['number'].disabled === true && els['back'].disabled === true, 'frozen');

  els['mute'].onclick();
  await sleep(20);
  check('mute tells the server too', (lastSent('mute') || {}).muted === true,
        JSON.stringify(lastSent('mute')));
  els['mute'].onclick();

  els['call'].onclick();
  await sleep(40);
  check('the red key hangs up', !!lastSent('hangup'), 'hangup sent');
  deliver({ type: 'call', state: 'idle', detail: 'the browser hung up' });
  await sleep(40);
  check('and the phone goes back on hook', status().includes('idle'), status());
  check('back to opus for whatever comes next', codecInUse(els) === 'opus', codecInUse(els));

  // ---- being called -------------------------------------------------------
  deliver({ type: 'call', state: 'incoming', account: '0', label: 'Front desk',
            number: '0612345678', name: 'Someone', codec: 'pcma' });
  await sleep(40);
  check('an incoming call rings', status().includes('ringing'), status());
  check('and says who it is from', status().includes('Someone'), status());
  check('and which line it came in on', status().includes('Front desk'), status());
  check('the green key offers to answer',
        els['call'].className.includes('answer') && els['call'].className.includes('ring'),
        els['call'].className);

  await els['call'].onclick();
  await sleep(60);
  check('answering says so, and nothing else', !!lastSent('answer'), 'answer sent');
  deliver({ type: 'call', state: 'up', account: '0', label: 'Front desk',
            number: '0612345678', name: 'Someone', codec: 'pcma' });
  await sleep(40);
  check('the answered call is connected', status().includes('connected'), status());

  deliver({ type: 'call', state: 'idle', detail: 'BYE' });
  await sleep(40);
  check('and it ends when the far end hangs up', status().includes('ended') ||
        status().includes('idle'), status());

  // ---- switching an account off on this phone ----------------------------
  // The configuration is the one place that says what this phone has on it,
  // so the switch edits the configuration: a # in front of a line is baresip's
  // own way of saying an account is off.
  check('a registered account has a switch, and it is on',
        !!rowSwitch(els, 0) && rowSwitch(els, 0).className === 'sw' &&
        !!rowSwitch(els, 0).onclick, 'present');
  rowSwitch(els, 0).onclick();
  await sleep(20);
  check('switching it off comments the line out, and keeps the text',
        storage['websip-server.accounts'] === '# ' + DESK,
        JSON.stringify(storage['websip-server.accounts']));
  check('and the server is told at once',
        lastSent('accounts').config === '# ' + DESK,
        JSON.stringify(lastSent('accounts')));

  deliver({ type: 'accounts', list: [{
    id: '0', line: 1, name: 'Front desk', address: 'sip:1001@pbx.test',
    server: 'pbx.test:5060 UDP', state: 'off', config: DESK, enabled: false,
    detail: 'switched off on this phone',
  }] });
  await sleep(20);
  check('a switched off account is grey, not green or red',
        els['account-list'].children[0].className.includes('off') &&
        !els['account-list'].children[0].className.includes('on') &&
        !els['account-list'].children[0].className.includes('bad'),
        els['account-list'].children[0].className);
  check('and it cannot be dialled from',
        els['pad'].children.every((b) => b.disabled), 'all disabled');

  rowSwitch(els, 0).onclick();
  await sleep(20);
  check('switching it back on uncomments it',
        storage['websip-server.accounts'] === DESK,
        JSON.stringify(storage['websip-server.accounts']));
  deliver({ type: 'accounts', list: [account('0', 'Front desk', 'registered')] });
  await sleep(20);

  // ---- more than one account ---------------------------------------------
  openRow(els, 0);
  els['config'].value = DESK + '\n' + MOBILE;
  els['config-save'].onclick();
  await sleep(20);
  deliver({ type: 'accounts', list: [
    account('0', 'Front desk', 'registered'),
    { ...account('1', 'Mobile', 'outbound'), detail: 'not registering, so calls can only go out' },
  ] });
  await sleep(20);
  check('both accounts get a row of their own',
        els['account-list'].children.length === 2,
        String(els['account-list'].children.length));
  check('and now that there is a choice, the picker appears',
        els['account-pick'].hidden === false &&
        els['account-pick'].children.length === 2 &&
        els['account-pick'].children[0].textContent === 'from: Front desk',
        els['account-pick'].children.map((o) => o.textContent).join(','));
  check('an outbound only line still counts as up',
        els['account-list'].children[1].className.includes('on'),
        els['account-list'].children[1].className);
  check('the badge counts the lines rather than naming one of them',
        els['lines-chip-text'].textContent === '2 lines', els['lines-chip-text'].textContent);

  // A line shared with another phone says so, because somebody who did not
  // expect to be sharing one should be able to see that they are.
  deliver({ type: 'accounts', list: [
    { ...account('0', 'Front desk', 'registered'), shared: 2 },
    { ...account('1', 'Mobile', 'outbound') },
  ] });
  await sleep(20);
  check('a shared registration says how many phones are on it',
        els['account-list'].children[0].textContent.includes('on 2 phones'),
        els['account-list'].children[0].textContent.slice(0, 50));

  els['account-pick'].value = '1';
  els['account-pick'].onchange();
  tap('9');
  await els['call'].onclick();
  await sleep(60);
  check('and the call goes out on the line that was picked',
        (lastSent('dial') || {}).account === '1', JSON.stringify(lastSent('dial')));
  deliver({ type: 'call', state: 'calling', account: '1', label: 'Mobile', number: '9' });
  await sleep(40);
  check('the line cannot be changed out from under a call',
        els['account-pick'].disabled === true, 'disabled');
  // A registration going round again in the middle of the call is what used to
  // leave the picker dead afterwards: the accounts redrew it while the call was
  // up, and the end of the call redrew everything except it.
  deliver({ type: 'accounts', list: [
    account('0', 'Front desk', 'registered'),
    account('1', 'Mobile', 'outbound'),
  ] });
  await sleep(20);
  deliver({ type: 'call', state: 'idle', detail: 'done' });
  await sleep(40);
  check('and it can be changed again once the call has ended',
        els['account-pick'].disabled === false, 'still disabled');

  // ---- the keyboard -------------------------------------------------------
  press('7');
  await sleep(20);
  check('a digit off the keyboard starts a number', els['number'].value === '7',
        JSON.stringify(els['number'].value));

  // A button keeps focus after it has been clicked, which used to stop the
  // keyboard working for the rest of the session.
  press('0', 'BUTTON');
  press('*', 'BUTTON');
  await sleep(20);
  check('the keyboard still works with a button focused',
        els['number'].value === '70*', els['number'].value);

  press('Backspace');
  await sleep(20);
  check('backspace deletes a digit', els['number'].value === '70', els['number'].value);

  // Typing into the accounts is typing, not dialling.
  press('5', 'TEXTAREA');
  await sleep(20);
  check('typing in a field does not dial', els['number'].value === '70', els['number'].value);

  press('Enter');
  await sleep(80);
  check('enter places the call', (lastSent('dial') || {}).target === '70',
        JSON.stringify(lastSent('dial')));
  deliver({ type: 'call', state: 'idle', detail: 'done' });
  await sleep(40);

  els['number'].value = '0800  1 2 3 abc';
  els['number'].oninput();
  check('the field keeps only what a telephone can dial',
        els['number'].value === '0800123', els['number'].value);

  // ---- an account that does not read --------------------------------------
  deliver({ type: 'accounts', list: [
    { id: '0', line: 1, name: 'line 1', state: 'unreadable', config: 'nonsense',
      detail: 'that is not a sip address' },
  ] });
  await sleep(20);
  check('a line that does not read is still on the screen, with the reason',
        els['account-list'].children.length === 1 &&
        els['account-list'].children[0].className.includes('bad') &&
        els['account-list'].children[0].textContent.includes('not a sip address'),
        els['account-list'].children[0].textContent.slice(0, 60));
  check('and a line that could not be read has no switch to turn on',
        rowSwitch(els, 0) === undefined, 'none');
  check('and the keypad goes dead with it',
        els['pad'].children.every((b) => b.disabled) && els['number'].value === '',
        'all disabled');
  check('and with no line up there is no picker either',
        els['account-pick'].hidden === true, 'hidden');

  // ---- being told about a call with the page closed -----------------------
  // Notifications are not a setting. With the permission already given the
  // page arranges them on its own, with nothing to find and nothing to tick.
  const notify = load();
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  const id = notify.storage['websip-server.phone'];
  const subscribed = notify.push.calls.find((c) => c.url === '/api/push/subscribe');
  check('a page that may notify does so without being asked to',
        !!subscribed && subscribed.body.phone === id &&
        subscribed.body.subscription.endpoint === 'https://push.test/abc',
        JSON.stringify(subscribed && subscribed.body.phone));
  check('and it hands the push service the key the server signs with',
        notify.push.subscribed && notify.push.calls.some((c) => c.url === '/api/push/key'),
        'subscribed');
  check('the worker is told which telephone this is, for when it is the only one left',
        notify.push.told.some((m) => m.type === 'push-phone' && m.phone === id),
        JSON.stringify(notify.push.told));
  check('the accounts screen is the accounts and nothing else',
        !html.includes('id="push-test"') && !html.includes('id="push-state"'),
        'no notifications section');

  // ---- the permission has not been asked for yet --------------------------
  const untouched = load({ permission: 'default' });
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
  const blocked = load({ permission: 'denied', subscribed: true });
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  check('a blocked site does not pretend to have arranged anything',
        !blocked.push.calls.some((c) => c.url === '/api/push/subscribe'),
        JSON.stringify(blocked.push.calls.map((c) => c.url)));
  check('and it tells the server to stop holding accounts on its behalf',
        blocked.push.calls.some((c) => c.url === '/api/push/unsubscribe'),
        JSON.stringify(blocked.push.calls.map((c) => c.url)));

  // An account that expects calls with no notifications behind it is a
  // telephone that goes quiet the moment the page closes, and that has no
  // symptom until the call has already been missed.
  deliver({ type: 'accounts', list: [account('0', 'Front desk', 'registered')] });
  await sleep(40);
  check('so the page says so, where it will be read before the call comes',
        blocked.els['push-warn'].hidden === false &&
        /blocked/.test(blocked.els['push-warn-text'].textContent),
        blocked.els['push-warn-text'].textContent.slice(0, 40));

  // The warning is the only place a notification problem is reported, so it is
  // also the way to the one tap that says why the telephone is silent.
  const asked = blocked.push.calls.length;
  blocked.els['push-warn'].onclick();
  await sleep(60);
  check('and tapping it is the test, with the answer in the log',
        blocked.push.calls.some((c) => c.url === '/api/push/test') &&
        blocked.push.calls.length > asked &&
        logged(blocked.els, 'sending a test notification'),
        JSON.stringify(blocked.push.calls.map((c) => c.url)));

  // ---- the accounts survive the page ---------------------------------------
  const kept = load({ storage: { 'websip-server.accounts': DESK } });
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  check('a page that opens again hands its accounts over on the hello',
        (lastSentOf(kept.sent, 'accounts') || {}).config === DESK,
        JSON.stringify(lastSentOf(kept.sent, 'accounts')));

  // ---- which speaker a handset uses ---------------------------------------
  // The page gets one say in it, and only one: that this is a call rather than
  // something playing. A system told so puts it on the earpiece.
  const handset = load({ storage: { 'websip-server.accounts': DESK } });
  await sleep(120);
  deliver(HELLO);
  deliver({ type: 'accounts', list: [account('0', 'Front desk', 'registered')] });
  await sleep(60);
  check('a call has not claimed the audio session before it starts',
        handset.session.history.length === 0, JSON.stringify(handset.session.history));

  handset.els['number'].value = '123';
  handset.els['number'].oninput();
  await handset.els['call'].onclick();
  await sleep(120);
  check('picking up says this is a call, which is what routes it to the earpiece',
        handset.session.type === 'play-and-record', handset.session.type);

  handset.els['call'].onclick();
  await sleep(120);
  check('and hanging up gives the routing back to the system',
        handset.session.type === 'auto', handset.session.type);

  // ---- two tabs on one telephone ------------------------------------------
  const taken = load();
  await sleep(120);
  deliver(HELLO);
  await sleep(40);
  global.WebSocket.last.close(4001);
  await sleep(40);
  check('a telephone opened somewhere else stops rather than fighting over it',
        logged(taken.els, 'opened in another window'), 'said so');

  // ---- a page nobody has touched yet --------------------------------------
  // Arming the ringer waits on a gesture that has not happened, and in some
  // browsers that wait never ends. Nothing else may be behind it: a telephone
  // whose lines only appear once you touch the screen looks broken.
  const cold = load({ untouched: true, storage: { 'websip-server.accounts': DESK } });
  await sleep(200);
  check('a page nobody has touched still opens its socket',
        !!global.WebSocket.last, 'connected');
  deliver(HELLO);
  await sleep(40);
  check('and hands its accounts over without waiting for a click',
        (lastSentOf(cold.sent, 'accounts') || {}).config === DESK,
        JSON.stringify(lastSentOf(cold.sent, 'accounts')));
  deliver({ type: 'accounts', list: [account('0', 'Front desk', 'registered')] });
  await sleep(40);
  check('so the accounts are on the opening screen before anybody touches it',
        cold.els['account-list'].children.length === 1 &&
        cold.els['account-empty'].hidden === true,
        String(cold.els['account-list'].children.length));
  check('and the ringer says it is still waiting for the click it needs',
        logged(cold.els, 'will not let an untouched page make a sound'), 'said so');

  // ---- without the flag there is no log on the page -----------------------
  // The ordinary case has nothing to read here: what a person needs is on the
  // accounts screen, which says what each line is doing and why.
  const quiet = load({ search: '' });
  await sleep(120);
  deliver(HELLO);
  deliver({ type: 'sip', lines: [
    { seq: 1, at: Date.now(), account: 'Front desk', dir: 'tx', text: 'REGISTER sip:pbx.test SIP/2.0' },
  ] });
  await sleep(40);
  check('without debug=1 the page keeps no log at all',
        quiet.els['debug'].children.length === 0 && quiet.els['debug'].hidden === true,
        String(quiet.els['debug'].children.length));

  deliver({ type: 'accounts', list: [
    account('0', 'Front desk', 'failed', { detail: '403 Forbidden' }),
  ] });
  await sleep(20);
  check('and a refused account still says so, which is what the log was for',
        quiet.els['account-list'].children[0].textContent.includes('403 Forbidden') &&
        quiet.els['line-error-text'].textContent.includes('403 Forbidden'),
        quiet.els['line-error-text'].textContent);

  // And with the flag it is on the background rather than in a window.
  check('with the flag it is the document background it writes to',
        els['debug'].id === 'debug' && els['debug'].hidden === false &&
        els['debug'].children.length > 0,
        String(els['debug'].children.length) + ' lines');

  // ---- a server that lost its key -----------------------------------------
  const rekeyed = load({ subscribed: true });
  rekeyed.push.key = 'BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4';
  await sleep(150);
  check('a server with a new key makes the browser subscribe again',
        logged(rekeyed.els, 'the server has a new key'), 'noticed');
  check('and says which push service is carrying it',
        logged(rekeyed.els, 'subscribed through'), 'logged');

  // ---- audio that does not arrive in the order it was sent ----------------
  //
  // A WebSocket cannot produce any of this: it delivers every frame, in order,
  // or it delivers nothing ever again. A datagram transport promises neither,
  // and the page has to be right about it before anything is carried on one.
  const wire = load();
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  deliver({ type: 'accounts', list: [account('0', 'Front desk', 'registered')] });
  deliver({ type: 'call', state: 'incoming', account: '0', label: 'Front desk',
            number: '0612345678', codec: 'pcma' });
  await sleep(40);
  await wire.els['call'].onclick(); // answering is what opens the microphone
  await sleep(60);
  deliver({ type: 'call', state: 'up', account: '0', label: 'Front desk',
            number: '0612345678', codec: 'pcma' });
  await sleep(60);

  const frames = () => wire.played.filter((m) => m && m.pcm);
  deliverAudio(1);
  deliverAudio(2);
  await sleep(20);
  check('audio that arrives in order is played', frames().length === 2,
        frames().length + ' frames');
  check('and nothing is missing in front of it', frames().every((f) => !f.gap), 'no seams');

  // Frame 3 goes missing and 4 arrives in its place.
  deliverAudio(4);
  await sleep(20);
  check('a frame that never arrived leaves a seam for the buffer to ramp',
        frames().length === 3 && frames()[2].gap === true, 'seam marked');

  // And now the missing one turns up, after the audio that came after it.
  const before = frames().length;
  deliverAudio(3);
  await sleep(20);
  check('a frame that arrives after its successor is not played',
        frames().length === before, frames().length + ' frames');

  deliverAudio(4);
  await sleep(20);
  check('and neither is the same frame twice', frames().length === before,
        frames().length + ' frames');

  deliverAudio(5);
  await sleep(20);
  check('the stream carries on from the newest frame, not the late one',
        frames().length === before + 1 && frames()[before].gap !== true,
        'no second seam');

  // ---- a network that drops in the middle of a call -----------------------
  //
  // The socket goes and the page puts everything down, because from here that
  // is what a dead socket means. The server has not noticed yet: it holds the
  // call for as long as it takes to find out, which is the whole reason a
  // handset that changes network gets its telephone back rather than a
  // stranger's. So the page reconnects into a call that is still going, and
  // has to pick the audio back up rather than sit in front of a live call
  // with the microphone shut.
  const cut = load();
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  deliver({ type: 'accounts', list: [account('0', 'Front desk', 'registered')] });
  deliver({ type: 'call', state: 'incoming', account: '0', label: 'Front desk',
            number: '0612345678', codec: 'pcma' });
  await sleep(40);
  await cut.els['call'].onclick();
  await sleep(60);
  deliver({ type: 'call', state: 'up', account: '0', label: 'Front desk',
            number: '0612345678', codec: 'pcma' });
  await sleep(60);

  const heard = () => cut.played.filter((m) => m && m.pcm).length;
  deliverAudio(1);
  await sleep(20);
  check('a call is carrying audio before the network goes', heard() === 1,
        heard() + ' frames');

  // The network goes. A browser closes the socket as soon as its own stack
  // says the interface has gone, which is long before the server finds out.
  global.WebSocket.last.close(1006);
  await sleep(60);
  check('the page puts the call down when the socket dies',
        !status2(cut).includes('connected'), status2(cut));

  // It comes back, and the server hands back the call it was still holding.
  await sleep(1300);
  deliver(HELLO);
  await sleep(60);
  deliver({ type: 'call', state: 'up', account: '0', label: 'Front desk',
            number: '0612345678', codec: 'pcma' });
  await sleep(120);
  check('and the page is on the call again', status2(cut).includes('connected'),
        status2(cut));

  const heardBefore = heard();
  deliverAudio(2);
  await sleep(40);
  check('the audio comes back with it', heard() > heardBefore,
        heard() + ' frames, was ' + heardBefore);
  check('and the microphone with it, so the far end is not talking to silence',
        !!lastSentOf(cut.sent, 'mute') === false && cut.els['mute'].disabled === false,
        'mic live');

  // ---- an account handed over in the address -------------------------------
  const linked = load({ hash: '#account=' + encodeURIComponent(DESK),
                        storage: { 'websip-server.accounts': MOBILE } });
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  check('an account in the address is added to the ones kept here',
        linked.storage['websip-server.accounts'] === MOBILE + '\n' + DESK,
        JSON.stringify(linked.storage['websip-server.accounts']));
  check('and handed over with them',
        (lastSentOf(linked.sent, 'accounts') || {}).config === MOBILE + '\n' + DESK,
        JSON.stringify(lastSentOf(linked.sent, 'accounts')));
  check('and the address bar no longer holds it',
        global.location.hash === '' && !global.location.href.includes('secret'),
        global.location.href);

  const relinked = load({ hash: '#account=' + encodeURIComponent(DESK),
                          storage: { 'websip-server.accounts': '# "Front desk" <sip:1001:old@PBX.test>\n' + MOBILE } });
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  check('a link for an account already here replaces its line, switched off or not',
        relinked.storage['websip-server.accounts'] === DESK + '\n' + MOBILE,
        JSON.stringify(relinked.storage['websip-server.accounts']));

  // A link followed while the page is open only changes the fragment.
  global.location.hash = '#account=' + encodeURIComponent(DESK.replace(':secret@', ':changed@'));
  for (const fn of global.listeners.hashchange || []) fn();
  await sleep(40);
  check('a link followed while the page is open is taken in and handed over',
        (lastSentOf(relinked.sent, 'accounts') || {}).config ===
          DESK.replace(':secret@', ':changed@') + '\n' + MOBILE && global.location.hash === '',
        JSON.stringify(lastSentOf(relinked.sent, 'accounts')));

  const junk = load({ hash: '#account=nonsense', storage: { 'websip-server.accounts': MOBILE } });
  await sleep(120);
  deliver(HELLO);
  await sleep(60);
  check('a link that holds no account changes nothing',
        junk.storage['websip-server.accounts'] === MOBILE && global.location.hash === '',
        JSON.stringify(junk.storage['websip-server.accounts']));

  console.log(failures ? '\n' + failures + ' failure(s)' : '\nall checks passed');
  process.exit(failures ? 1 : 0);
})();
