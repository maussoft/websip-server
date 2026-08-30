'use strict';

// The dialer. The page holds a call between exactly two browsers; everything
// underneath is Opus over a WebSocket, and the console pane shows it happening.

const BOOT = performance.now();
const $ = (id) => document.getElementById(id);
const logEl = $('log');
const sinkEl = $('sink');
const ROOM = location.pathname.replace(/^\/c\//, '');

// Which call is this browser's own, kept beside the telephone account because
// it is the same kind of thing: something about this browser rather than about
// this call. The app opens at "/", which is a page that reads this and goes
// straight there.
//
// Only a call the server has just minted is written here, and the mark saying
// so is read before anything can rewrite the address bar. A URL somebody else
// sent arrives without one, so opening it borrows their call for as long as
// the page is open and leaves your own number where it was.
const ROOM_KEY = 'websocket-audio-server.room';
const MINTED_PARAM = 'new';
const MINTED = new URLSearchParams(location.search).has(MINTED_PARAM);

function claimRoom() {
  if (!MINTED) return;
  try {
    localStorage.setItem(ROOM_KEY, ROOM);
  } catch (e) {
    // Private mode, or storage switched off. The app mints another one next
    // time, which is a worse telephone but still a telephone.
  }
  // And the mark comes out of the address bar, so what gets shared or
  // bookmarked from here is the call and nothing else.
  try {
    const url = new URL(location.href);
    url.searchParams.delete(MINTED_PARAM);
    history.replaceState(null, '', url.pathname + url.search + url.hash);
  } catch (e) {
    // An address bar that will not be rewritten is not worth a failed boot.
  }
}


function randomHex(chars) {
  const bytes = new Uint8Array(chars / 2);
  crypto.getRandomValues(bytes);
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
}

// SESSION identifies this browser rather than this connection, so that moving
// from wifi to mobile data reconnects as the same party instead of arriving as
// a third one. It is kept per tab and survives a reload.
const SESSION = (() => {
  const key = 'websocket-audio-server.session';
  try {
    const stored = sessionStorage.getItem(key);
    if (stored && /^[0-9a-f]{8,64}$/.test(stored)) return stored;
    const fresh = randomHex(16);
    sessionStorage.setItem(key, fresh);
    return fresh;
  } catch (e) {
    return randomHex(16); // private mode, or storage switched off
  }
})();

// ---------------------------------------------------------------- console --

function stamp() {
  const t = (performance.now() - BOOT) / 1000;
  return '[' + t.toFixed(3).padStart(8, ' ') + ']';
}

// Long calls print thousands of lines, and a log nobody will scroll back that
// far into is not worth the memory.
const LOG_LINES = 400;

function log(msg, cls, href) {
  // Follow the tail only when the reader is already there, so scrolling back
  // through the log is not yanked away on the next line.
  const atTail = logEl.scrollTop + logEl.clientHeight >= logEl.scrollHeight - 24;

  const line = document.createElement('div');
  const time = document.createElement('span');
  time.className = 't';
  time.textContent = stamp() + ' ';
  const text = document.createElement('span');
  if (cls) text.className = cls;
  text.textContent = msg;
  line.append(time, text);
  if (href) {
    const a = document.createElement('a');
    a.href = href;
    a.textContent = href;
    line.append(a);
  }
  logEl.append(line);
  while (logEl.childElementCount > LOG_LINES) logEl.removeChild(logEl.firstChild);
  if (atTail) logEl.scrollTop = logEl.scrollHeight;
}

const ok = (m) => log(m, 'ok');
const err = (m) => log(m, 'err');

function probe(name, present) {
  log(('probe: ' + name + ' ').padEnd(40, '.') + (present ? ' ok' : ' MISSING'), present ? null : 'err');
  return !!present;
}

// ------------------------------------------------------------------ state --

// Negotiated by the server so both browsers always agree.
let audio = { sampleRate: 48000, channels: 1, frameMs: 20, bitrate: 24000 };
let frameSize = 960;
let frameUs = 20000;

let state = 'boot'; // boot, idle, live, ended, error
let stateError = '';

let ctx, stream, micTrack, sock;
let encoder, decoder, decoderConfig;
let captureNode, playbackNode, silentSink, sourceNode, streamDest;

let selfId = null, peerId = null, peerActive = false, peerMuted = false;
let isFirst = false; // arrived first, and so holds the line
let active = false, muted = false, callStart = 0;

let txSeq = 0, txPackets = 0, txBytes = 0;
let rxPackets = 0, rxBytes = 0, rxLost = 0, rxTs = 0, lastSeq = null;
let queued = 0, underruns = 0, shed = 0, sawFirstPacket = false;
let gapTs = new Set(); // decoder timestamps whose packet followed a loss
let txStalled = 0;   // packets dropped because the socket was backed up
let rtt = null;      // round trip through the server, null until measured
let micTs = 0;

let reconnectDelay = 1000;
let reconnectTimer = null;
let stopped = false;  // the server turned us away, or we hung up
let lineBusy = false; // the room looked full, which may only be temporary

const BUSY_ATTEMPTS = 8;
const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

let outputApi = null;  // 'context', 'element', or null
let outputs = [];
let currentSink = '';

let txLevel = 0, rxLevel = 0, txShown = 0, rxShown = 0;

// The codec in use with the other party. Two browsers always speak Opus; a
// telephone call speaks whatever its network chose, which is usually G.711.
let codec = 'opus';
let narrowband = null;   // the G.711 path, built only when it is needed
let earlyMedia = false;  // the network is sending audio before anyone answered

// Who is on the far end, when the far end is a telephone rather than a browser.
let callerNumber = '', callerName = '';

// The telephone line: the account this server registers with on our behalf,
// and where that stands.
let sipStatus = { state: 'off' };
let dialNumber = '';

// CODEC_TYPE is the first byte of a binary message, which names what follows.
const CODEC_TYPE = { opus: 0x01, pcmu: 0x02, pcma: 0x03 };

let ringCtx = null;      // a context of its own, so ringing needs no call
let ringGain = null;
let ringOsc = [];
let ringTimer = null;
let ringWanted = null;   // 'incoming', 'ringback', 'busy', or null
let ringComplained = false;
let titleTimer = null;
let busyUntil = 0;       // beep until this moment after the far end hangs up
let busyTimer = null;
let everConnected = false;

// ----------------------------------------------------------------- ringing --

// Two cadences, both at 425 Hz, the European tone. Ringback is the slow pulse
// the caller hears while the far phone is ringing; incoming is the double ring
// the called party hears.
const CADENCE = {
  // A steady 425 Hz for the network tones, and a struck bell for the ring.
  ringback: { period: 5.0, bursts: [[0, 1.0]], voice: 'tone', peak: 0.16 },
  incoming: { period: 3.2, bursts: [[0, 0.45], [0.65, 0.45]], voice: 'bell', peak: 0.22 },
  busy: { period: 1.0, bursts: [[0, 0.5]], voice: 'tone', peak: 0.16 },
};

// buildVoice makes the sound itself. The oscillators run continuously and the
// cadence is cut into them later by the envelope.
function buildVoice(c, voice, dest) {
  const running = [];

  if (voice !== 'bell') {
    const osc = c.createOscillator();
    osc.type = 'sine';
    osc.frequency.value = 425;
    osc.connect(dest);
    osc.start();
    running.push(osc);
    return running;
  }

  // A telephone bell is a striker bouncing between two gongs, which is heard
  // as a fast warble over a metallic tone. A low frequency oscillator on the
  // gain gives the warble; the partials give it the metal.
  const warble = c.createGain();
  warble.gain.value = 0.45;
  warble.connect(dest);

  const lfo = c.createOscillator();
  lfo.type = 'sine';
  lfo.frequency.value = 21;
  const depth = c.createGain();
  depth.gain.value = 0.45;
  lfo.connect(depth).connect(warble.gain);
  lfo.start();
  running.push(lfo);

  for (const [hz, weight] of [[1046, 0.6], [1318, 0.4], [2093, 0.12]]) {
    const osc = c.createOscillator();
    osc.type = 'sine';
    osc.frequency.value = hz;
    const level = c.createGain();
    level.gain.value = weight;
    osc.connect(level).connect(warble);
    osc.start();
    running.push(osc);
  }
  return running;
}

// busyActive reports whether the line is still beeping at the far end's exit.
function busyActive() {
  return busyUntil > 0 && performance.now() < busyUntil;
}

// BUSY_MS is how long the busy tone beeps after the far end hangs up. It is
// short on purpose: it is an explanation, not a punishment, and the line has
// to be free again quickly because the other party may well be calling
// straight back.
const BUSY_MS = 3000;

// startBusy beeps for a moment after the other party hangs up, the way a phone
// does, and then puts this handset down too.
function startBusy() {
  busyUntil = performance.now() + BUSY_MS;
  if (busyTimer) clearTimeout(busyTimer);
  busyTimer = setTimeout(() => {
    busyTimer = null;
    busyUntil = 0;
    // The far end ended the call, so end this one too, and go back to waiting
    // rather than ringing at a line nobody is on.
    if (state === 'live') hangUp(false);
    else render();
  }, BUSY_MS + 100);
}

function clearBusy() {
  busyUntil = 0;
  if (busyTimer) {
    clearTimeout(busyTimer);
    busyTimer = null;
  }
}

function stopTone() {
  if (ringTimer) {
    clearInterval(ringTimer);
    ringTimer = null;
  }
  for (const osc of ringOsc) {
    try { osc.stop(); osc.disconnect(); } catch (e) { /* already stopped */ }
  }
  ringOsc = [];
  if (ringGain) {
    try { ringGain.disconnect(); } catch (e) { /* already gone */ }
    ringGain = null;
  }
}

// startTone runs an oscillator continuously and shapes the cadence with the
// gain, which keeps the rhythm on the audio clock rather than a timer.
function startTone(c, kind) {
  stopTone();
  const cadence = CADENCE[kind];

  ringGain = c.createGain();
  ringGain.gain.value = 0;
  ringGain.connect(c.destination);
  ringOsc = buildVoice(c, cadence.voice, ringGain);

  const schedule = () => {
    const base = c.currentTime + 0.02;
    for (const [at, length] of cadence.bursts) {
      const on = base + at;
      const gain = ringGain.gain;
      gain.setValueAtTime(0, on);
      // A quick attack, so a bell sounds struck rather than faded in.
      gain.linearRampToValueAtTime(cadence.peak, on + (cadence.voice === 'bell' ? 0.008 : 0.02));
      if (cadence.voice === 'bell') {
        // And a decay across the burst, the way a struck bell dies away.
        gain.exponentialRampToValueAtTime(cadence.peak * 0.28, on + length);
      } else {
        gain.setValueAtTime(cadence.peak, on + length - 0.02);
      }
      gain.linearRampToValueAtTime(0, on + length + 0.012);
    }
  };
  schedule();
  ringTimer = setInterval(schedule, cadence.period * 1000);
}

// ensureRingCtx prepares the ringer. A browser will not make noise on a page
// nobody has touched, so this can legitimately fail before the first click.
async function ensureRingCtx() {
  if (!ringCtx) ringCtx = new AudioContext();
  if (ringCtx.state === 'suspended') {
    try {
      await ringCtx.resume();
    } catch (e) { /* still held */ }
  }
  return ringCtx.state === 'running';
}

// A tab nobody is looking at can still be flagged, and a title needs no
// permission and no audio, so it works even when ringing does not.
function startTitleFlash() {
  if (titleTimer) return;
  let lit = false;
  titleTimer = setInterval(() => {
    lit = !lit;
    document.title = lit ? '\u260e INCOMING CALL' : 'websocket-audio-server';
  }, 800);
}

function stopTitleFlash() {
  if (titleTimer) {
    clearInterval(titleTimer);
    titleTimer = null;
  }
  document.title = 'websocket-audio-server';
}

// ------------------------------------------------------------- desktop app --

// The desktop client shows this page in a system webview and usually keeps its
// window hidden in the tray, where a flashing title has nobody to flash at, so
// it gets told instead. Wails' IPC is the webview's own postMessage bridge,
// which is a platform API rather than anything this page was served with, and
// that is the only reason it is reachable from this origin at all; 'EE' is its
// emit-an-event opcode. A browser has neither bridge and all of this folds
// down to nothing.
const desktopSend = (() => {
  const chromeWebview = window.chrome && window.chrome.webview;
  if (chromeWebview && chromeWebview.postMessage) {
    return (m) => chromeWebview.postMessage(m);
  }
  const webkitHandler = window.webkit && window.webkit.messageHandlers &&
    window.webkit.messageHandlers.external;
  if (webkitHandler) return (m) => webkitHandler.postMessage(m);
  return null;
})();

let desktopRing = '';
let desktopTimer = null;

// The caller id has to travel with the event, because the client cannot read it
// out of this page and a notice saying only that something is ringing is not
// worth putting on screen. A telephone call arrives as an active peer one frame
// before its caller id does, the server sending 'state' and then 'info', so
// this waits a moment for the name to catch up rather than announcing nobody.
function updateDesktopRing() {
  if (!desktopSend) return;
  if (desktopTimer) clearTimeout(desktopTimer);
  desktopTimer = setTimeout(sendDesktopRing, 120);
}

function sendDesktopRing() {
  desktopTimer = null;

  const ringing = state === 'idle' && peerActive;
  // The label is part of the key, so a caller id that still lands late corrects
  // a notice that has already gone out rather than being swallowed.
  const key = ringing ? peerLabel() : '';
  if (key === desktopRing) return;
  desktopRing = key;

  try {
    desktopSend('EE' + JSON.stringify({
      name: 'phone:ring',
      data: [{
        ringing,
        label: ringing ? peerLabel() : '',
        name: ringing ? callerName : '',
        number: ringing ? callerNumber : '',
      }],
    }));
  } catch (e) {
    // A webview that will not take the message is not worth breaking the page
    // over: the page in front of the user still works perfectly well without.
  }
}

// ---------------------------------------------------------- notifications --

// Being told about a call this page was not open for.
//
// This is Web Push, which every current browser speaks. The browser subscribes
// with its own vendor's push service and hands the result here; the server
// encrypts each message to keys only this browser holds and signs it with a
// keypair it generated for itself. Google, Apple and Mozilla carry the
// envelope for their own browsers and cannot open it, and there is no account
// with any of them to sign up for: that keypair is the whole arrangement.
//
// It is what turns a page into a telephone. The server keeps the line
// registered after the page has closed, so a call still arrives; this is how
// somebody gets told that one has.

// None of it is a setting. A telephone that rings is what this is for, so the
// page arranges notifications on every visit and says so on the page itself
// when it cannot. The one part that is not ours to decide is the browser's
// permission, which only a person can give and only in answer to a touch, so
// that is asked once at the first touch and the answer reported rather than
// remembered.

let swReg = null;
let pushSub = null;    // the browser's subscription, which every room shares
let pushReady = false; // the server is holding one for this call
let pushDetail = '';
let pushAsked = false;

function pushSupported() {
  return window.isSecureContext && 'serviceWorker' in navigator &&
    'PushManager' in window && 'Notification' in window;
}

function pushPermission() {
  try {
    return Notification.permission;
  } catch (e) {
    return 'unsupported';
  }
}

// initPush registers the worker and arranges what it can without asking
// anybody anything. The subscription goes up on every visit, which is what
// heals a server that has been restarted since the last one.
async function initPush() {
  if (!pushSupported()) {
    probe('push notifications', false);
    if (!window.isSecureContext) {
      log('push: notifications need https, like the microphone does');
    } else if (!isStandalone && isHandheld()) {
      log('push: on iOS this needs the page added to the home screen first');
    }
    renderPush();
    return;
  }
  probe('push notifications', true);

  try {
    swReg = await navigator.serviceWorker.register('/sw.js', { scope: '/' });
    // Ask outright whether there is a newer one. A browser checks on its own
    // schedule, and an app resumed from the switcher rather than opened may
    // never navigate at all, so a handset can run a worker from a deploy ago
    // indefinitely with nothing on screen to say so.
    try {
      await swReg.update();
    } catch (e) {
      // Offline, or the browser would rather not. It still has the one it has.
    }
    await navigator.serviceWorker.ready;
  } catch (e) {
    swReg = null;
    err('push: the service worker would not register: ' + e.message);
    renderPush();
    return;
  }
  const worker = swReg.installing || swReg.waiting || swReg.active;
  log('push: service worker ' + (worker ? worker.state : 'missing') +
      (swReg.waiting ? ', with a newer one waiting' : ''));
  navigator.serviceWorker.addEventListener('message', onWorkerMessage);

  switch (pushPermission()) {
    case 'granted':
      try {
        await arrangePush();
        ok('push: this phone will ring with the page closed');
      } catch (e) {
        pushDetail = e.message;
        err('push: could not arrange notifications: ' + e.message);
      }
      break;
    case 'denied':
      pushDetail = 'this site is blocked from showing notifications, which only ' +
        'the browser\'s settings for the site can undo';
      err('push: ' + pushDetail);
      // It can never show anything again, so the server should stop holding a
      // subscription for it and stop keeping a line open on its behalf.
      try {
        await dropPush();
      } catch (e) {
        // The server lets it go on its own soon enough.
      }
      break;
    default:
      log('push: waiting for a touch, which is the only thing allowed to ask ' +
          'for the permission');
  }
  renderPush();
}

// askPush is the permission, asked at the first touch of the page. Every
// browser requires the gesture and none of them will show the prompt without
// one, so this rides on the same first touch that arms the ringer.
async function askPush() {
  if (pushAsked || !swReg || !pushSupported()) return;
  if (pushPermission() !== 'default') return;
  pushAsked = true;

  let answer = 'default';
  try {
    answer = await Notification.requestPermission();
  } catch (e) {
    answer = 'default';
  }
  if (answer !== 'granted') {
    pushDetail = answer === 'denied'
      ? 'this site is blocked from showing notifications, which only the ' +
        'browser\'s settings for the site can undo'
      : 'the prompt was dismissed, so this phone will only ring while the page is open';
    log('push: ' + pushDetail);
    renderPush();
    return;
  }
  try {
    await arrangePush();
    ok('push: this phone will ring with the page closed');
  } catch (e) {
    pushDetail = e.message;
    err('push: could not arrange notifications: ' + e.message);
  }
  renderPush();
}

// arrangePush subscribes, if this browser has not already, and tells the
// server which room the subscription is for.
//
// The server's key is checked against the one an existing subscription was
// made with. A server that generated a new keypair cannot send to a
// subscription bound to the old one, and the symptom of not noticing is a
// telephone that silently never rings again.
async function arrangePush() {
  const res = await fetch('/api/push/key');
  if (!res.ok) throw new Error('this server is not offering notifications');
  const { key } = await res.json();
  const appKey = keyBytes(key);

  let sub = await swReg.pushManager.getSubscription();
  if (sub && !sameKey(sub.options && sub.options.applicationServerKey, appKey)) {
    log('push: the server has a new key, subscribing again');
    await sub.unsubscribe();
    sub = null;
  }
  if (!sub) {
    sub = await swReg.pushManager.subscribe({
      // Not optional: a browser only carries a push that something is going
      // to show, which for a ringing telephone is what we wanted anyway.
      userVisibleOnly: true,
      applicationServerKey: appKey,
    });
  }
  pushSub = sub;

  const sent = await fetch('/api/push/subscribe', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ room: ROOM, subscription: sub.toJSON() }),
  });
  if (!sent.ok) throw new Error('the server refused the subscription');

  // The worker is told the room as well, because it is the one still around
  // when the browser decides to replace the subscription with nothing open.
  if (swReg.active) swReg.active.postMessage({ type: 'push-room', room: ROOM });
  pushReady = true;
  // And the server is told which subscription is this browser's own, so that
  // ringing the room does not ring the handset placing the call.
  sendPushEndpoint();
  pushDetail = '';
  log('push: subscribed through ' + serviceOf(sub.endpoint));
}

// dropPush tells the server to stop, for this room. It is what a browser that
// has had its permission taken away owes the server, which would otherwise
// hold a telephone line open to notify something that can never be notified.
async function dropPush() {
  const sub = pushSub || (swReg && await swReg.pushManager.getSubscription());
  pushReady = false;
  if (!sub) return;
  await fetch('/api/push/unsubscribe', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ room: ROOM, endpoint: sub.endpoint }),
  });
  if (swReg && swReg.active) swReg.active.postMessage({ type: 'push-forget', room: ROOM });
}

// serviceOf is the host of a push endpoint. The rest of it is the capability
// to send this browser a notification and does not belong in a log.
function serviceOf(endpoint) {
  try {
    return new URL(endpoint).host;
  } catch (e) {
    return 'the push service';
  }
}

// testPush is the one tap that answers "why is my telephone silent". The
// server posts to the push service and waits for the answer, and the answer is
// nearly always a sentence saying what is wrong, so it goes on the screen as
// the push service said it rather than as a summary of it.
async function testPush() {
  const note = $('push-state');
  const button = $('push-test');
  button.disabled = true;
  note.textContent = 'sending...';
  try {
    const res = await fetch('/api/push/test', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ room: ROOM }),
    });
    if (!res.ok) throw new Error('the server answered ' + res.status);
    const { tried } = await res.json();
    if (!tried || !tried.length) {
      pushDetail = 'the server has no subscription for this call, so nothing was sent';
      err('push: the server has nothing to send to for this call');
    } else {
      const failed = tried.filter((t) => t.error);
      if (!failed.length) {
        pushDetail = 'sent to ' + tried.length +
          (tried.length === 1 ? ' device. ' : ' devices. ') +
          'If nothing appeared, it was stopped below the browser: look at this ' +
          'app\'s notification settings on the device.';
        ok('push: the test went to ' + tried.map((t) => t.service).join(', '));
      } else {
        pushDetail = failed.map((t) => t.service + ': ' + t.error).join('; ');
        failed.forEach((t) => err('push: ' + t.service + ' refused it: ' + t.error));
      }
    }
  } catch (e) {
    pushDetail = e.message;
    err('push: the test failed: ' + e.message);
  }
  button.disabled = false;
  renderPush();
}

// renderPushWarning is the line on the page itself, for the case that has no
// symptom until it is too late: a telephone line that works while you are
// looking at it and goes quiet the moment the page is closed. It says so while
// the phone is still in your hand rather than after the call was missed.
function renderPushWarning() {
  const warn = $('push-warn');
  if (!warn) return;
  const expectingCalls = sipSettings.enabled && sipSettings.register !== false;
  if (!expectingCalls || pushReady) {
    warn.hidden = true;
    return;
  }
  warn.hidden = false;
  $('push-warn-text').textContent = !pushSupported()
    ? 'This browser will not carry notifications, so calls only arrive while ' +
      'this page is open.'
    : pushPermission() === 'denied'
      ? 'Notifications are blocked for this site. Allow them in the browser\'s ' +
        'settings for it, or calls will only arrive while this page is open.'
      : 'Calls will only arrive while this page is open, until notifications ' +
        'are arranged.';
}

function renderPush() {
  const test = $('push-test');
  if (test) test.hidden = !pushReady;

  renderPushWarning();

  const note = $('push-state');
  if (!note) return;
  if (!pushSupported()) {
    note.textContent = window.isSecureContext
      ? 'This browser will not carry notifications. On an iPhone, add this page to ' +
        'the home screen and open it from there.'
      : 'Notifications need https, the same as the microphone does.';
    return;
  }
  if (pushDetail) {
    note.textContent = pushDetail;
    return;
  }
  note.textContent = pushReady
    ? 'This device is notified when a call comes in, and the server holds the ' +
      'telephone line open after you close the page.'
    : 'Arranging notifications, so calls arrive with this page closed.';
}

// onWorkerMessage is a push the worker did not turn into a notification,
// because this page was in front of somebody at the time. It is also the news
// that a call is waiting, which a page whose socket died while it was in the
// background would otherwise be the last to hear.
function onWorkerMessage(e) {
  const msg = e.data || {};
  if (msg.type !== 'push-ring') return;
  log('push: the server says the telephone is ringing');
  wakeSocket();
}

// hushNotification takes down the notification for a call that has stopped
// ringing, whether it was answered here, answered somewhere else, or given up
// on. The worker cannot work that out and should not try: this is the only
// place that knows.
let notified = false;

function hushNotification() {
  const ringing = state === 'idle' && peerActive;
  if (ringing) {
    notified = true;
    return;
  }
  if (!notified) return;
  notified = false;
  if (swReg && swReg.active) swReg.active.postMessage({ type: 'push-answered' });
}

// keyBytes turns the server's base64url key into the raw point subscribe()
// wants. It will not take the string.
function keyBytes(text) {
  const padded = text.replace(/-/g, '+').replace(/_/g, '/') +
    '='.repeat((4 - (text.length % 4)) % 4);
  const raw = atob(padded);
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
  return out;
}

function sameKey(stored, wanted) {
  if (!stored) return false;
  const a = new Uint8Array(stored);
  if (a.length !== wanted.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== wanted[i]) return false;
  }
  return true;
}

// armRinger tries, at load, to win the right to make a sound, so a call that
// arrives later can ring on its own.
//
// A browser will not let an untouched page make noise, and there is no API to
// ask for an exemption. There is one door: a site that has been granted the
// microphone is trusted to play audio. A phone page is granted the microphone
// as soon as it has placed one call, so from the second visit onward this
// usually succeeds.
async function armRinger() {
  let permission = 'unknown';
  try {
    const status = await navigator.permissions.query({ name: 'microphone' });
    permission = status.state;
    // If the grant arrives later, take the chance to arm the ringer then.
    status.onchange = () => {
      permission = status.state;
      if (status.state === 'granted') primeRinger();
    };
  } catch (e) {
    // Not every browser reports microphone permission this way.
  }
  log('ringer: microphone permission is ' + permission);

  if (await ensureRingCtx()) {
    ok('ringer: armed, this page may ring without being clicked');
    return;
  }
  log('ringer: the browser will not let an untouched page make a sound');
  if (permission !== 'granted') {
    log('ringer: allow the microphone for this site, ticking "remember this ' +
        'decision", and it will ring by itself from then on');
  }
  log('ringer: or set this site\'s autoplay permission to allow audio');
  log('ringer: the overlay is asking for the click that lifts this');
}

// callSession tells the system that this is a telephone call rather than
// something playing.
//
// It is the only say a page gets in which speaker a handset uses. There is no
// API for the earpiece, and there is not going to be one: the routing belongs
// to the operating system, which knows about the proximity sensor, the
// headphones, the car and the watch, and a web page does not. What the Audio
// Session API offers instead is the intent. "play-and-record" is what a call
// is, and a system that is told so puts a phone held against an ear on the
// earpiece, the way it does for every other call on the device.
//
// Safari has it from 17. Chrome does not yet, on any platform, which is why a
// call in it comes out of the loudspeaker with nothing to be done about it
// from here. It costs four lines to be ready for that to change.
function callSession(onCall) {
  const session = navigator.audioSession;
  if (!session) return;
  try {
    session.type = onCall ? 'play-and-record' : 'auto';
  } catch (e) {
    // A browser that has the object but not this type is no worse off than
    // one that has neither.
  }
}

// ------------------------------------------------------------ the handheld --

// isStandalone reports whether this is the installed app rather than a tab in
// a browser. iOS only carries a push to a page that was added to the home
// screen, and the two spellings are Safari's own and everybody else's.
const isStandalone = window.matchMedia('(display-mode: standalone)').matches ||
  navigator.standalone === true;

function isHandheld() {
  return window.matchMedia('(pointer: coarse)').matches;
}

// enterFullscreen takes the whole screen on a phone. It must be called while
// the tap is still on the stack, which is why it comes before anything that
// awaits. iOS has no fullscreen for ordinary elements; installing the page to
// the home screen is the way there, which the manifest already provides for.
function enterFullscreen() {
  if (!isHandheld()) return;
  const el = document.documentElement;
  if (!el.requestFullscreen) return;
  el.requestFullscreen({ navigationUI: 'hide' })
    .then(() => log('screen: fullscreen'))
    .catch(() => { /* refused, and the page is fine without it */ });
}

// A call is a long stretch of not touching the screen, which is exactly when a
// phone would otherwise lock itself.
let wakeLock = null;

async function keepScreenAwake() {
  if (!navigator.wakeLock) return;
  // Safari drops the lock whenever the tab is backgrounded, even briefly, and
  // the release event does not always arrive before the page is visible
  // again. Trust the sentinel's own flag rather than our record of it, or a
  // stale reference stops the lock from ever being taken again.
  if (wakeLock && !wakeLock.released) return;
  try {
    wakeLock = await navigator.wakeLock.request('screen');
    wakeLock.onrelease = () => { wakeLock = null; };
    log('screen: staying awake for the call');
  } catch (e) {
    // Only allowed on a visible page, and refused outright where the API is
    // present but the platform will not honour it.
  }
}

function releaseScreen() {
  if (!wakeLock) return;
  wakeLock.release().catch(() => {});
  wakeLock = null;
}

// showRingGate asks for the one click the browser insists on before a page may
// make a sound, and says plainly why it is asking. The click is the whole
// point, so any click on the overlay will do. The rest of the phone carries on
// behind it, so ignoring it costs ringing and nothing else.
function showRingGate() {
  const gate = $('gate');
  gate.hidden = false;
  log('ringer: waiting for a click, which is the only thing that lets a page ring');

  let dismissed = false;
  gate.onclick = async () => {
    if (dismissed) return;
    dismissed = true;
    gate.hidden = true;
    enterFullscreen(); // first, while the tap still counts as one
    if (await ensureRingCtx()) {
      ok('ringer: armed by your click, this phone can ring now');
      primeRinger(); // a call may already have been waiting for this
    } else {
      err('ringer: still blocked, set this site\'s autoplay permission to allow audio');
    }
  };
}

// primeRinger arms the ringer on the first interaction of any kind, so a call
// arriving later can actually be heard.
function primeRinger() {
  ensureRingCtx().then((ready) => {
    // A ring that was held back when it started should begin now rather than
    // wait for the call to change state again.
    if (ready && ringWanted === 'incoming' && ringOsc.length === 0) {
      startTone(ringCtx, 'incoming');
      log('ringer: released by your click, ringing now');
    }
  });
}

function updateRinging() {
  // Either party may place the call, so the ring follows the green key rather
  // than the line: the one who pressed it first is the caller and hears
  // ringback, and the other one's phone rings until it picks up.
  // A call arriving outranks the tail of a busy tone. The far end hanging up
  // and calling straight back is common, and a leftover tone must not swallow
  // the ring that follows it.
  let want = null;
  if (state === 'idle' && peerActive) want = 'incoming';
  else if (busyActive()) want = 'busy';
  else if (state === 'live' && !peerActive && !earlyMedia) want = 'ringback';

  if (want === ringWanted) return;
  ringWanted = want;
  stopTone();

  if (want === 'incoming') startTitleFlash();
  else stopTitleFlash();

  if (!want) {
    log('ringer: stopped');
    return;
  }
  if (want === 'busy') {
    const c = ctx || ringCtx;
    if (c) {
      startTone(c, 'busy');
      log('ringer: busy tone, the other party hung up');
    }
    return;
  }
  if (want === 'ringback') {
    // The caller just clicked to pick up, so the call context is running.
    if (ctx) {
      startTone(ctx, 'ringback');
      log('ringer: ringback, waiting for the other party' +
          (peerId ? ' to answer' : ' to arrive'));
    }
    return;
  }
  ensureRingCtx().then((ready) => {
    if (ringWanted !== 'incoming') return; // the call moved on while we waited
    if (!ready) {
      if (!ringComplained) {
        ringComplained = true;
        log('ringer: the browser holds audio until this page is clicked once');
      }
      return;
    }
    startTone(ringCtx, 'incoming');
    log('ringer: the other party is calling');
  });
}

// --------------------------------------------------------------- rendering --

function render() {
  const status = $('status');
  const call = $('call');

  // Remember that a real conversation happened, so a departure can be told
  // apart from somebody who never picked up in the first place.
  if (state === 'live' && peerActive) everConnected = true;

  let cls = 'idle';
  let msg = '';
  switch (state) {
    case 'boot':
      msg = 'starting';
      break;
    case 'idle':
      if (peerActive) { cls = 'ringing'; msg = 'incoming call from: ' + peerLabel(); }
      // A number in the field is what the green key rings, so say that
      // rather than talking about the room it is standing in front of.
      else if (dialNumber.trim()) msg = 'press the green key to call: ' + dialNumber.trim();
      else if (!peerId) msg = 'press the green key to start the call';
      else msg = 'press the green key to call: ' + peerLabel();
      break;
    case 'live':
      if (busyActive()) { cls = 'ended'; msg = 'the other party hung up'; }
      else if (!peerId) { cls = 'ringing'; msg = 'on the line, nobody else here yet'; }
      else if (!peerActive) {
        cls = 'ringing';
        msg = earlyMedia ? 'connecting: ' + peerLabel() : 'ringing: ' + peerLabel();
      }
      else { cls = 'live'; msg = peerMuted ? 'connected, they are muted' : 'connected'; }
      break;
    case 'ended':
      cls = 'ended';
      msg = 'call ended';
      break;
    case 'error':
      cls = 'error';
      msg = stateError || 'error';
      break;
  }
  status.className = 'status ' + cls;
  $('status-text').textContent = msg;

  const live = state === 'live';
  call.className = 'key big ' + (live ? 'hangup' : 'answer') +
    (state === 'idle' && peerActive ? ' ring' : '');
  call.title = live ? 'hang up' : (peerActive ? 'answer' : 'call');
  call.disabled = state === 'boot' || state === 'error';

  const role = $('role');
  // Who holds the line, which is a fact about the room rather than a
  // permission: either party may press the green key. The telephone line
  // chip stands in the same corner and means something else by "line", so
  // the badge steps aside whenever that chip is up. Until the room has said
  // who arrived first the badge is only the way into the settings, and there
  // has to be one of those on the page at all times, so it says so instead.
  const seated = state !== 'boot' && state !== 'error';
  role.hidden = sipSettings.enabled;
  role.textContent = seated ? (isFirst ? 'your line' : 'their line') : 'settings';
  role.classList.toggle('owns', seated && isFirst);

  $('mute').disabled = !live;
  $('mute').classList.toggle('on', muted);

  // The pad dials numbers and sends tones, and both of those need a
  // telephone line. Without one there is nowhere for a digit to go, so every
  // key that puts one there goes dead, an open pad closes itself, and the
  // field goes back to being the room's name.
  // While a call is up the pad sends tones down it rather than composing a
  // number, so the field and its rubber have nothing left to do.
  const dialable = lineActive();
  $('dial-input').disabled = !dialable || live;
  $('dial-back').disabled = !dialable || live;
  for (const b of $('pad').children) b.disabled = !dialable;
  if (!dialable && dialNumber) { dialNumber = ''; paintDial(); }

  renderLine();
  renderPushWarning();
  // Walking out of a call by mistake is not a thing a telephone should let you
  // do with one tap.
  $('new-room').disabled = live;
  $('speaker').disabled = !live || !outputApi;
  if (!live) $('devices').hidden = true;

  updateRinging();
  updateDesktopRing();
  hushNotification();
}

function setState(s) {
  state = s;
  render();
}

function paintMeters() {
  txShown = Math.max(txLevel, txShown * 0.86);
  rxShown = Math.max(rxLevel, rxShown * 0.86);
  $('tx-level').style.width = (txShown * 100).toFixed(1) + '%';
  $('rx-level').style.width = (rxShown * 100).toFixed(1) + '%';
  requestAnimationFrame(paintMeters);
}

// level turns a block of samples into something a bar can show.
function level(samples) {
  let sum = 0;
  for (let i = 0; i < samples.length; i++) sum += samples[i] * samples[i];
  const rms = Math.sqrt(sum / samples.length);
  return Math.min(1, Math.sqrt(rms) * 1.7);
}

// latencyParts breaks the delay down into the pieces this program controls, so
// the figure on screen can be explained rather than merely displayed.
function latencyParts() {
  const network = rtt === null ? 0 : rtt / 2; // one way, half the measured trip
  const buffer = queued * audio.frameMs;    // audio waiting in the jitter buffer
  const frame = audio.frameMs;              // gathered before encoding can start
  const output = ctx ? (ctx.outputLatency || ctx.baseLatency || 0) * 1000 : 0;
  return { network, buffer, frame, output, total: network + buffer + frame + output };
}

// grade colours a figure the way a call feels: comfortable, noticeable, bad.
function grade(el, ms, fair, poor) {
  el.classList.remove('good', 'fair', 'poor');
  el.classList.add(ms >= poor ? 'poor' : ms >= fair ? 'fair' : 'good');
}

function paintFigures() {
  const latency = $('fig-latency');
  const buffer = $('fig-buffer');
  const trip = $('fig-rtt');

  if (state !== 'live') {
    for (const el of [latency, buffer, trip]) {
      el.textContent = '\u2014';
      el.classList.remove('good', 'fair', 'poor');
    }
    return;
  }

  const p = latencyParts();
  latency.textContent = Math.round(p.total) + ' ms';
  grade(latency, p.total, 150, 300);

  buffer.textContent = Math.round(p.buffer) + ' ms';
  grade(buffer, p.buffer, 100, 200);

  if (rtt !== null) {
    trip.textContent = Math.round(rtt) + ' ms';
    grade(trip, rtt, 100, 250);
  } else {
    trip.textContent = '\u2014';
    trip.classList.remove('good', 'fair', 'poor');
  }
}

function startTimer() {
  setInterval(() => {
    if (state !== 'live') {
      $('timer').textContent = '';
      return;
    }

    const s = Math.floor((performance.now() - callStart) / 1000);
    $('timer').textContent =
      String(Math.floor(s / 60)).padStart(2, '0') + ':' + String(s % 60).padStart(2, '0');
  }, 250);

  setInterval(paintFigures, 400);
}

// ------------------------------------------------------------------ codecs --

// opusHead builds the identification header a decoder may ask for when packets
// arrive raw instead of inside an Ogg or WebM container.
function opusHead(channels) {
  const b = new Uint8Array(19);
  b.set([0x4f, 0x70, 0x75, 0x73, 0x48, 0x65, 0x61, 0x64]); // "OpusHead"
  b[8] = 1;             // version
  b[9] = channels;
  b[10] = 312 & 0xff;   // pre-skip, the usual libopus lookahead
  b[11] = 312 >> 8;
  b[12] = 48000 & 0xff; // original input rate
  b[13] = (48000 >> 8) & 0xff;
  b[14] = (48000 >> 16) & 0xff;
  b[15] = (48000 >> 24) & 0xff;
  b[16] = 0; b[17] = 0; // output gain
  b[18] = 0;            // channel mapping family
  return b;
}

// firstSupported walks candidate configs and returns the first the browser
// accepts, so a missing tuning knob degrades instead of failing.
async function firstSupported(kind, candidates) {
  const api = kind === 'encoder' ? AudioEncoder : AudioDecoder;
  for (const cfg of candidates) {
    try {
      const res = await api.isConfigSupported(cfg);
      if (res && res.supported) return cfg;
    } catch (e) {
      // An unknown enum value throws; try the next, simpler candidate.
    }
  }
  return null;
}

async function setupEncoder() {
  encoder = new AudioEncoder({ output: onEncoded, error: (e) => err('encoder: ' + e.message) });
  const base = {
    codec: 'opus',
    sampleRate: audio.sampleRate,
    numberOfChannels: audio.channels,
    bitrate: audio.bitrate,
  };
  const cfg = await firstSupported('encoder', [
    { ...base, opus: { frameDuration: frameUs, application: 'voip', useinbandfec: true, complexity: 9 } },
    { ...base, opus: { frameDuration: frameUs, useinbandfec: true } },
    { ...base, opus: { frameDuration: frameUs } },
    base,
  ]);
  if (!cfg) throw new Error('no usable opus encoder configuration');
  encoder.configure(cfg);
  ok('encoder: opus ' + cfg.sampleRate + 'Hz ' + cfg.numberOfChannels + 'ch ' +
     cfg.bitrate + 'bps frame=' + audio.frameMs + 'ms [' +
     (cfg.opus ? Object.keys(cfg.opus).join(',') : 'defaults') + ']');
}

async function setupDecoder() {
  decoder = new AudioDecoder({ output: onDecoded, error: (e) => err('decoder: ' + e.message) });
  const base = { codec: 'opus', sampleRate: audio.sampleRate, numberOfChannels: audio.channels };
  decoderConfig = await firstSupported('decoder', [
    { ...base, description: opusHead(audio.channels) },
    base,
  ]);
  if (!decoderConfig) throw new Error('no usable opus decoder configuration');
  decoder.configure(decoderConfig);
  ok('decoder: opus ' + base.sampleRate + 'Hz ' + base.numberOfChannels + 'ch' +
     (decoderConfig.description ? ' [OpusHead]' : ' [no description]'));
}

// resetDecoder clears codec state when the stream on the wire restarts, which
// happens whenever the other party reloads or a new one arrives.
function resetDecoder() {
  rxTs = 0;
  lastSeq = null;
  sawFirstPacket = false;
  gapTs.clear();
  if (playbackNode) playbackNode.port.postMessage('reset');
  // The resampler carries the tail of the previous stream in its history, and
  // a new one has nothing to do with it.
  if (narrowband) narrowband.reset();
  if (!decoder || decoder.state === 'closed') return;
  try {
    decoder.reset();
    decoder.configure(decoderConfig);
  } catch (e) {
    err('decoder: reset failed ' + e.message);
  }
}

// ------------------------------------------------------------- audio graph --

function setupGraph() {
  captureNode = new AudioWorkletNode(ctx, 'capture-processor', {
    numberOfInputs: 1,
    numberOfOutputs: 1,
    outputChannelCount: [1],
    processorOptions: { frameSize },
  });
  captureNode.port.onmessage = (e) => onCaptured(e.data);

  sourceNode = ctx.createMediaStreamSource(stream);
  sourceNode.connect(captureNode);

  // The capture node emits nothing, but a node only runs while it is part of a
  // path to the destination, so route it there through a silent gain.
  silentSink = ctx.createGain();
  silentSink.gain.value = 0;
  captureNode.connect(silentSink).connect(ctx.destination);

  playbackNode = new AudioWorkletNode(ctx, 'playback-processor', {
    numberOfInputs: 0,
    numberOfOutputs: 1,
    outputChannelCount: [1],
    processorOptions: {
      targetFrames: 3,
      highFrames: 5,
      maxFrames: 25,
      statEvery: Math.round(audio.sampleRate / 128),
    },
  });
  playbackNode.port.onmessage = (e) => {
    if (e.data && e.data.stat) {
      queued = e.data.queued;
      if (e.data.underruns > underruns) {
        underruns = e.data.underruns;
        log('jitter: underrun, refilling buffer (' + underruns + ' total)');
      }
      if (e.data.shed > shed) {
        const gave = (e.data.shed - shed) * audio.frameMs;
        shed = e.data.shed;
        log('jitter: buffer too deep, gave back ' + gave + 'ms of delay');
      }
    }
  };

  log('graph: mic -> capture(' + frameSize + ') -> encoder -> ws');
  log('graph: ws -> decoder -> jitter(3 frames, ' + 3 * audio.frameMs + 'ms) -> out');
}

// routeOutput decides how playback reaches the speakers, picking whichever
// device selection API this browser offers.
async function routeOutput() {
  if (typeof ctx.setSinkId === 'function') {
    outputApi = 'context';
    playbackNode.connect(ctx.destination);
    log('output: AudioContext.setSinkId available, device is selectable');
  } else if (typeof sinkEl.setSinkId === 'function') {
    outputApi = 'element';
    // Route through a media element, the only object older browsers let you
    // point at a specific output device.
    streamDest = ctx.createMediaStreamDestination();
    playbackNode.connect(streamDest);
    sinkEl.srcObject = streamDest.stream;
    try {
      await sinkEl.play();
    } catch (e) {
      err('output: media element refused to start: ' + e.message);
    }
    log('output: HTMLMediaElement.setSinkId available, device is selectable');
  } else {
    outputApi = null;
    playbackNode.connect(ctx.destination);
    log('output: no setSinkId in this browser, following the system default');
  }
  // setSinkId picks between the devices the browser is willing to name, which
  // on a handset does not include the earpiece: that switch belongs to the
  // system. callSession above is the whole of what a page can say about it.
  await refreshOutputs();
}

async function refreshOutputs() {
  try {
    const devices = await navigator.mediaDevices.enumerateDevices();
    outputs = devices.filter((d) => d.kind === 'audiooutput');
    log('output: ' + outputs.length + ' device(s) offered by the browser');
  } catch (e) {
    outputs = [];
    err('output: could not list devices: ' + e.message);
  }
  renderDevices();
}

function renderDevices() {
  const list = $('device-list');
  list.textContent = '';
  if (!outputApi) {
    const p = document.createElement('p');
    p.textContent = 'This browser cannot choose an output device.';
    list.append(p);
    return;
  }
  if (outputs.length === 0) {
    const p = document.createElement('p');
    p.textContent = 'No selectable outputs. The system decides where audio goes, ' +
      'and the earpiece or loudspeaker switch on a phone is not exposed to the web.';
    list.append(p);
    return;
  }
  outputs.forEach((d, i) => {
    const b = document.createElement('button');
    b.textContent = d.label || ('output ' + (i + 1));
    b.setAttribute('aria-checked', String(d.deviceId === currentSink ||
      (currentSink === '' && (d.deviceId === 'default' || i === 0))));
    b.onclick = () => selectOutput(d.deviceId, b.textContent);
    list.append(b);
  });
}

async function selectOutput(deviceId, label) {
  // The choice is made, so the panel has done its job either way. What
  // happened is reported in the log rather than by leaving it hanging open.
  $('devices').hidden = true;
  try {
    if (outputApi === 'context') await ctx.setSinkId(deviceId);
    else if (outputApi === 'element') await sinkEl.setSinkId(deviceId);
    currentSink = deviceId;
    ok('output: switched to ' + label);
  } catch (e) {
    err('output: could not switch: ' + e.message);
  }
  renderDevices();
}

// ----------------------------------------------------------- audio in, out --

// onCaptured encodes one frame of microphone audio, with whichever codec the
// other party turned out to speak.
function onCaptured(pcm) {
  txLevel = muted ? 0 : level(pcm);
  if (codec !== 'opus') {
    micTs += frameUs;
    if (muted || !narrowband) return;
    // G.711 is a lookup away, so there is no encoder to be configured and no
    // callback to wait for: the payload exists by the end of this line.
    sendAudio(CODEC_TYPE[codec], narrowband.encode(pcm));
    return;
  }
  if (muted || !encoder || encoder.state !== 'configured') {
    micTs += frameUs; // keep the clock running so timestamps stay continuous
    return;
  }
  const data = new AudioData({
    format: 'f32',
    sampleRate: audio.sampleRate,
    numberOfFrames: pcm.length,
    numberOfChannels: audio.channels,
    timestamp: micTs,
    data: pcm,
  });
  micTs += frameUs;
  try {
    encoder.encode(data);
  } finally {
    data.close();
  }
}

// onEncoded puts a finished Opus packet on the wire.
function onEncoded(chunk) {
  const payload = new Uint8Array(chunk.byteLength);
  chunk.copyTo(payload);
  sendAudio(CODEC_TYPE.opus, payload);
}

// sendAudio frames one payload and sends it. The first byte says which codec
// it is, so the far end never has to guess and neither side has to wait for a
// handshake before it can change.
function sendAudio(kind, payload) {
  if (!sock || sock.readyState !== WebSocket.OPEN) return;

  // A socket that cannot keep up will queue everything handed to it, and that
  // queue is pure latency: the listener hears audio recorded seconds ago. Drop
  // instead, so a stall costs a gap rather than permanent delay.
  const ceiling = Math.max(512, Math.round(audio.bitrate / 8 * 0.2));
  if (sock.bufferedAmount > ceiling) {
    txStalled++;
    return;
  }

  const buf = new ArrayBuffer(5 + payload.byteLength);
  const view = new DataView(buf);
  view.setUint8(0, kind);
  view.setUint32(1, txSeq >>> 0); // sequence number
  new Uint8Array(buf, 5).set(payload);
  txSeq = (txSeq + 1) >>> 0;
  sock.send(buf);
  txPackets++;
  txBytes += buf.byteLength;
}

// setCodec switches what this page speaks. It is called when the server says
// what the telephone at the other end negotiated, which it only learns once
// the call is being set up.
function setCodec(name) {
  if (!CODEC_TYPE[name]) name = 'opus';
  if (name === codec && (name === 'opus' || narrowband)) return;
  codec = name;
  if (name === 'opus') {
    narrowband = null;
    ok('codec: opus, which the server relays without looking inside it');
  } else {
    narrowband = new Telephony.NarrowbandCodec(name, audio.sampleRate);
    ok('codec: g.711 ' + (name === 'pcma' ? 'a-law' : 'mu-law') +
       ', encoded here because the server carries no codecs');
    log('codec: ' + audio.sampleRate + 'Hz <-> 8000Hz either side of it');
  }
  resetDecoder();
}

// onDecoded hands PCM to the jitter buffer running in the audio thread.
function onDecoded(frame) {
  const opts = { planeIndex: 0, format: 'f32-planar' };
  let pcm;
  try {
    pcm = new Float32Array(frame.allocationSize(opts) / 4);
    frame.copyTo(pcm, opts);
  } catch (e) {
    frame.close();
    err('decoder: copy failed ' + e.message);
    return;
  }
  const gap = gapTs.delete(frame.timestamp);
  frame.close();
  rxLevel = level(pcm);
  playbackNode.port.postMessage({ pcm, gap }, [pcm.buffer]);
}

function onAudioMessage(buf) {
  const bytes = new Uint8Array(buf);
  if (bytes.length <= 5) return;
  const kind = bytes[0];
  if (kind !== CODEC_TYPE.opus && kind !== CODEC_TYPE.pcmu && kind !== CODEC_TYPE.pcma) return;
  const seq = new DataView(buf).getUint32(1);

  let gapped = false;
  if (lastSeq !== null) {
    const gap = (seq - lastSeq - 1) >>> 0;
    // A large value means reordering rather than loss; TCP rules that out, so
    // only count small forward gaps.
    if (gap > 0 && gap < 1000) {
      rxLost += gap;
      gapped = true;
    }
  }
  lastSeq = seq;

  rxPackets++;
  rxBytes += bytes.length;
  if (!sawFirstPacket) {
    sawFirstPacket = true;
    const name = kind === CODEC_TYPE.opus ? 'opus'
      : kind === CODEC_TYPE.pcma ? 'g.711 a-law' : 'g.711 mu-law';
    ok('rx: first packet, ' + (bytes.length - 5) + ' byte ' + name + ' frame');
  }

  if (kind !== CODEC_TYPE.opus) {
    // A telephone can start talking before the server has told us which law
    // it settled on, so the packet itself is taken as the answer.
    const law = kind === CODEC_TYPE.pcma ? 'pcma' : 'pcmu';
    if (!narrowband || codec !== law) setCodec(law);
    if (!playbackNode || !narrowband) return;
    const pcm = narrowband.decode(bytes.subarray(5));
    rxLevel = level(pcm);
    playbackNode.port.postMessage({ pcm, gap: gapped }, [pcm.buffer]);
    return;
  }

  if (!decoder || decoder.state !== 'configured') return;
  // The ramp that hides the seam has to go on the frame this packet decodes
  // into, which arrives later and by another route; the timestamp is the only
  // thing that ties the two together. A frame the decoder never emits would
  // leave its timestamp here for good, so the set is not allowed to grow.
  if (gapped) {
    if (gapTs.size > 50) gapTs.clear();
    gapTs.add(rxTs);
  }
  decoder.decode(new EncodedAudioChunk({
    type: 'key', // every Opus packet stands alone
    timestamp: rxTs,
    duration: frameUs,
    data: buf.slice(5),
  }));
  rxTs += frameUs;
}

// -------------------------------------------------------------- signalling --

function send(obj) {
  if (sock && sock.readyState === WebSocket.OPEN) sock.send(JSON.stringify(obj));
}

function sendState() {
  send({ type: 'state', muted, active });
}

function onControl(msg) {
  switch (msg.type) {
    case 'hello':
      selfId = msg.self;
      peerId = msg.peer || null;
      peerActive = false;
      peerMuted = false;
      isFirst = !!msg.first;
      if (msg.audio) audio = msg.audio;
      frameSize = Math.round(audio.sampleRate * audio.frameMs / 1000);
      frameUs = audio.frameMs * 1000;
      ok('net: session ' + selfId + ' room ' + msg.room +
         (isFirst ? ' (first here, you hold the line)' : ' (second here, they hold the line)'));
      log('net: negotiated opus ' + audio.sampleRate + 'Hz ' + audio.channels + 'ch ' +
          audio.frameMs + 'ms ' + audio.bitrate + 'bps');
      // The server needs the account before it can register, and it holds it
      // only in memory, so it is handed over again on every reconnect. The
      // same goes for the subscription: the server keeps it against this
      // connection, and a reconnect is a new one.
      sendSipConfig();
      sendPushEndpoint();
      break;
    case 'role':
      isFirst = !!msg.first;
      log('role: ' + (isFirst ? 'you hold the line now'
                              : 'the other party holds the line'));
      break;
    case 'peer-join':
      peerId = msg.peer;
      peerActive = false;
      peerMuted = false;
      clearBusy(); // somebody is back, stop beeping at the empty line
      ok('peer: ' + peerId + ' joined');
      resetDecoder();
      break;
    case 'peer-leave':
      log('peer: ' + (msg.peer || peerId) + ' left');
      peerId = null;
      peerActive = false;
      callerNumber = callerName = '';
      earlyMedia = false;
      setCodec('opus'); // the next party in this room is a browser until told otherwise
      rxLevel = 0;
      resetDecoder();
      if (state === 'live' && everConnected) {
        everConnected = false;
        startBusy();
      }
      break;
    case 'peer-codec':
      // The far end is a telephone, and its network chose the codec. This is
      // the only moment either side learns what to speak.
      setCodec(msg.codec || 'opus');
      break;
    case 'peer-info':
      callerNumber = msg.number || '';
      callerName = msg.name || '';
      if (callerNumber || callerName) log('line: the caller is ' + peerLabel());
      break;
    case 'sip-status':
      sipStatus = msg;
      log('line: ' + msg.state + (msg.detail ? ' \u2014 ' + msg.detail : '') +
          (msg.account ? ' [' + msg.account + ']' : ''),
          msg.state === 'failed' ? 'err' : msg.state === 'registered' ? 'ok' : null);
      render();
      break;
    case 'sip-progress':
      // The network is playing its own ringback, or an announcement saying
      // why this call is not going to work. Either is worth more than a tone
      // we generate, so stop making one over the top of it.
      earlyMedia = true;
      log('line: audio from the network, using it instead of our own ringback');
      break;
    case 'sip-ended':
      log('line: the telephone call ended' + (msg.detail ? ': ' + msg.detail : ''));
      // A call that was refused, or that failed before it ever reached this
      // room, has no party to say goodbye on its behalf. Without this the
      // page sits listening to its own ringback at a line that is not there.
      if (state === 'live' && !peerActive) {
        hangUp(false);
        startBusy();
      }
      break;
    case 'peer-bye':
      // The other party put its handset down. Do the same, and beep for a
      // moment so it is clear the call ended rather than merely went quiet.
      log('peer: hung up');
      peerActive = false;
      peerMuted = false;
      rxLevel = 0;
      resetDecoder();
      if (state === 'live') {
        hangUp(false);
        startBusy();
      }
      break;
    case 'peer-state':
      peerMuted = !!msg.muted;
      peerActive = !!msg.active;
      log('peer: ' + (peerActive ? 'picked up' : 'on the line') +
          ', microphone ' + (peerMuted ? 'muted' : 'live'));
      break;
    case 'peer-echo':
      // Hand the far side's own timestamp straight back to it.
      send({ type: 'echo-reply', t: msg.t });
      break;
    case 'peer-echo-reply':
      // Timer precision is deliberately coarse in browsers, so a loopback
      // call legitimately measures zero. Zero is an answer, not a missing one.
      rtt = Math.max(0, performance.now() - msg.t);
      break;
    case 'error':
      err('server: ' + msg.code + ': ' + msg.message);
      stateError = msg.message;
      // A full room is not necessarily final. A party that dropped off the
      // network still holds its slot until the server times it out, so this
      // is worth waiting on; anything else is a real refusal.
      if (msg.code === 'room_full') lineBusy = true;
      else stopped = true;
      break;
  }
  render();
}

// connect opens the socket and resolves once the server has said hello.
function connect() {
  const url = (location.protocol === 'https:' ? 'wss://' : 'ws://') +
    location.host + '/ws/' + ROOM + '?s=' + SESSION;
  log('net: connecting ' + url);

  return new Promise((resolve, reject) => {
    let greeted = false;
    sock = new WebSocket(url);
    sock.binaryType = 'arraybuffer';

    sock.onopen = () => ok('net: websocket open');

    sock.onmessage = (e) => {
      if (typeof e.data === 'string') {
        let msg;
        try {
          msg = JSON.parse(e.data);
        } catch (_) {
          return;
        }
        onControl(msg);
        if (msg.type === 'hello' && !greeted) {
          greeted = true;
          resolve();
        }
        return;
      }
      onAudioMessage(e.data);
    };

    sock.onerror = () => err('net: socket error');

    sock.onclose = (e) => {
      log('net: closed code=' + e.code + (e.reason ? ' reason=' + e.reason : ''),
          e.code === 1000 ? null : 'err');
      peerId = null;
      peerActive = false;
      if (!greeted) {
        reject(new Error(stopped ? 'refused by the server' : 'closed before hello'));
        return;
      }
      if (stopped) return;
      scheduleReconnect();
      render();
    };
  });
}

// dial connects, waiting out a line that only looks full.
async function dial() {
  let wait = 1000;
  for (let attempt = 1; attempt <= BUSY_ATTEMPTS; attempt++) {
    lineBusy = false;
    try {
      await connect();
      return true;
    } catch (e) {
      if (stopped || !lineBusy) throw e;
      if (attempt === BUSY_ATTEMPTS) break;
      log('net: the line is busy, trying again in ' + (wait / 1000).toFixed(1) + 's');
      await sleep(wait);
      wait = Math.min(wait * 1.6, 8000);
    }
  }
  stopped = true;
  return false;
}

function scheduleReconnect() {
  // One loop at a time. Anything that can ask for a reconnect can ask while
  // one is already pending, and two of these running together double on every
  // failure until there is nothing else the page is doing.
  if (stopped || reconnectTimer) return;
  log('net: reconnecting in ' + (reconnectDelay / 1000).toFixed(1) + 's');
  reconnectTimer = setTimeout(async () => {
    reconnectTimer = null;
    try {
      if (!await dial()) {
        stateError = 'the call is full';
        setState('error');
        return;
      }
      reconnectDelay = 1000;
      resetDecoder();
      sendState();
      ok('net: reconnected');
      // Coming back from a dropped connection puts the phone on the line
      // again, which means it is waiting for a call rather than finished.
      if (state === 'ended') setState('idle');
      else render();
    } catch (e) {
      reconnectDelay = Math.min(reconnectDelay * 2, 10000);
      scheduleReconnect();
    }
  }, reconnectDelay);
}

// wakeSocket brings the connection back now rather than at the end of whatever
// backoff it happened to be in the middle of. A notification arriving is news
// that the socket missed, and the reason it missed it is usually that a
// handheld put the page to sleep and closed it underneath.
function wakeSocket() {
  if (stopped || (sock && sock.readyState === WebSocket.OPEN)) return;
  if (reconnectTimer) {
    clearTimeout(reconnectTimer);
    reconnectTimer = null;
  }
  reconnectDelay = 1000;
  scheduleReconnect();
}

// -------------------------------------------------------------- the dialer --

async function startAudio() {
  // Say what this is before asking for the microphone, because on a handset
  // the answer decides which hole the sound comes out of.
  callSession(true);
  log('mic: requesting access');
  stream = await navigator.mediaDevices.getUserMedia({
    audio: {
      channelCount: audio.channels,
      sampleRate: audio.sampleRate,
      echoCancellation: true,
      noiseSuppression: true,
      autoGainControl: true,
    },
    video: false,
  });
  micTrack = stream.getAudioTracks()[0];
  const s = micTrack.getSettings();
  ok('mic: ' + (micTrack.label || 'default device'));
  log('mic: ' + (s.sampleRate || audio.sampleRate) + 'Hz ' + (s.channelCount || 1) + 'ch' +
      ' aec=' + (s.echoCancellation ? 'on' : 'off') +
      ' ns=' + (s.noiseSuppression ? 'on' : 'off') +
      ' agc=' + (s.autoGainControl ? 'on' : 'off'));

  // Built inside the click that picked up, and with the microphone already
  // live, so the context starts without running into the autoplay policy.
  ctx = new AudioContext({ sampleRate: audio.sampleRate, latencyHint: 'interactive' });
  ctx.onstatechange = () => log('audio: state ' + ctx.state);
  log('audio: context rate=' + ctx.sampleRate + 'Hz state=' + ctx.state +
      ' latency=' + ((ctx.baseLatency || 0) * 1000).toFixed(1) + 'ms');
  if (ctx.sampleRate !== audio.sampleRate) {
    throw new Error('opus needs ' + audio.sampleRate + 'Hz, this device gave ' + ctx.sampleRate + 'Hz');
  }
  if (ctx.state === 'suspended') await ctx.resume();

  await ctx.audioWorklet.addModule('/worklets/capture-processor.js');
  log('worklet: capture-processor registered');
  await ctx.audioWorklet.addModule('/worklets/playback-processor.js');
  log('worklet: playback-processor registered');

  await setupEncoder();
  await setupDecoder();
  setupGraph();
  await routeOutput();
}

function stopAudio() {
  try {
    if (encoder && encoder.state !== 'closed') encoder.close();
    if (decoder && decoder.state !== 'closed') decoder.close();
  } catch (e) {
    // Closing a codec that already failed is not worth reporting.
  }
  encoder = decoder = null;

  for (const node of [sourceNode, captureNode, playbackNode, silentSink, streamDest]) {
    if (node) node.disconnect();
  }
  sourceNode = captureNode = playbackNode = silentSink = streamDest = null;

  if (sinkEl.srcObject) sinkEl.srcObject = null;
  if (stream) stream.getTracks().forEach((t) => t.stop());
  stream = null;
  micTrack = null;

  if (ctx) {
    ctx.close();
    ctx = null;
  }
  releaseScreen();
  callSession(false);
  txLevel = rxLevel = 0;
  muted = false;
  outputApi = null;
  outputs = [];
}

async function pickUp() {
  $('call').disabled = true;
  log(peerActive ? 'call: answering' : 'call: placing the call');
  try {
    await startAudio();
  } catch (e) {
    err('panic: ' + (e.name === 'NotAllowedError' ? 'microphone permission denied' : e.message));
    stateError = 'could not start audio';
    stopAudio();
    setState('error');
    return;
  }
  active = true;
  callStart = performance.now();
  sendState();
  setState('live');
  keepScreenAwake();
  ok('call: audio running, press m to mute');
}

// hangUp puts the handset down. The line stays open, because the socket is
// what keeps this browser on its call URL and a phone that has hung up is
// still a phone that can be rung. Closing the socket instead is what leaves
// the room, and after that nothing can reach this page until somebody presses
// a key: the other party's ring would arrive at a browser that is no longer
// there to hear it.
//
// tell is false when the far end is the one that ended the call, so that a
// goodbye is not bounced straight back at it.
function hangUp(tell = true) {
  log('call: hanging up');
  stopTone();
  ringWanted = null;
  clearBusy();
  everConnected = false;
  const wasLive = state === 'live';
  active = false;
  earlyMedia = false;
  callerNumber = callerName = '';
  // Say plainly that the call is over rather than only that the microphone
  // stopped, or the other party reads it as a call it is still placing and
  // sits there listening to ringback.
  if (tell && wasLive && peerId) send({ type: 'bye' });
  sendState();
  stopAudio();
  peerActive = false;
  if (sock && sock.readyState === WebSocket.OPEN) {
    setState('idle'); // back to waiting, still reachable
    return;
  }
  // The connection itself is what went away. Climb back onto the line rather
  // than sitting there waiting to be told to: a phone that has hung up should
  // become reachable again without anybody touching it.
  setState('ended');
  if (!stopped) scheduleReconnect();
}

async function onCallKey() {
  if (state === 'live') return hangUp();
  if (state === 'ended') {
    log('call: redialling');
    stopped = false;
    reconnectDelay = 1000;
    try {
      await dial();
    } catch (e) {
      err('panic: ' + e.message);
      stateError = 'could not reach the server';
      setState('error');
      return;
    }
    setState('idle');
  }
  // A number in the field is a number to ring. An empty field is the room,
  // which is what the placeholder has been saying all along.
  if (dialNumber.trim() && lineActive()) return dialOut();

  // Picking the handset up with nobody on the line is placing a call, and the
  // other party may not have the page open to hear it. Answering one is not,
  // and neither is dialling a number down the telephone line, which is why
  // the page says which of the three this is rather than leaving the server
  // to tell them apart from a state message they all send.
  const calling = !peerActive;
  await pickUp();
  if (calling && state === 'live') send({ type: 'ring' });
}

function toggleMute() {
  if (state !== 'live') return;
  muted = !muted;
  if (micTrack) micTrack.enabled = !muted;
  sendState();
  log('mic: ' + (muted ? 'muted' : 'live'));
  render();
}

// ------------------------------------------------------------------- stats --

function startEchoProbe() {
  setInterval(() => {
    if (state !== 'live' || !peerId) {
      rtt = null;
      return;
    }
    send({ type: 'echo', t: performance.now() });
  }, 2000);
}

let lastStat = { tx: 0, rx: 0, at: performance.now() };
function startStats() {
  setInterval(() => {
    const now = performance.now();
    const dt = (now - lastStat.at) / 1000;
    const txKbps = (txBytes - lastStat.tx) * 8 / dt / 1000;
    const rxKbps = (rxBytes - lastStat.rx) * 8 / dt / 1000;
    const moved = txBytes !== lastStat.tx || rxBytes !== lastStat.rx;
    lastStat = { tx: txBytes, rx: rxBytes, at: now };
    if (!moved) return;
    const p = latencyParts();
    log('lat: mouth to ear about ' + Math.round(p.total) + 'ms = net ' +
        Math.round(p.network) + ' + jitter ' + Math.round(p.buffer) +
        ' + frame ' + Math.round(p.frame) + ' + output ' + Math.round(p.output));
    log('stat: tx ' + txPackets + 'p ' + txKbps.toFixed(1) + 'kbit/s | ' +
        'rx ' + rxPackets + 'p ' + rxKbps.toFixed(1) + 'kbit/s | ' +
        'jbuf ' + queued + 'f/' + queued * audio.frameMs + 'ms' +
        (rtt === null ? '' : ' | rtt ' + rtt.toFixed(0) + 'ms') +
        ' | shed ' + shed + ' | underruns ' + underruns +
        ' | lost ' + rxLost +
        (txStalled ? ' | tx-stalled ' + txStalled : ''));
  }, 5000);
}

// ------------------------------------------------------- the telephone line --

// The account this server registers with on our behalf. It is kept in this
// browser, because it belongs to the person sitting here rather than to the
// server: the server holds it only while this page is open, and a second
// browser opening the same call URL has its own, or none.
const SIP_KEY = 'websocket-audio-server.sip';

const BLANK_SIP = {
  enabled: false,
  server: '',
  port: 5060,
  transport: 'udp',
  domain: '',
  user: '',
  authUser: '',
  password: '',
  displayName: '',
  register: true,
  expires: 300,
};

function loadSip() {
  try {
    const raw = localStorage.getItem(SIP_KEY);
    if (!raw) return { ...BLANK_SIP };
    return { ...BLANK_SIP, ...JSON.parse(raw) };
  } catch (e) {
    // Private mode, storage switched off, or something else wrote nonsense
    // here. A phone with no line is still a phone.
    return { ...BLANK_SIP };
  }
}

let sipSettings = loadSip();

function saveSip() {
  try {
    localStorage.setItem(SIP_KEY, JSON.stringify(sipSettings));
  } catch (e) {
    err('line: could not save the settings: ' + e.message);
  }
}

// An account can also arrive in the URL, which is what lets a QR code stand in
// for typing eleven fields into a telephone by hand. It is one parameter
// holding the whole JSON config, base64url encoded: a QR code grows with every
// character, and a dozen separate query parameters is a wall of squares that
// no camera reads on the first try.
const SIP_PARAM = 'sip';

// sanitizeSip keeps whatever the URL carried to the shape the rest of the
// phone expects. The server is handed this straight afterwards, so a field of
// the wrong type has to be turned into the right one here rather than found
// out over there.
function sanitizeSip(raw) {
  const text = (v) => (v == null ? '' : String(v).trim());
  const whole = (v, fallback, min) => {
    const n = parseInt(v, 10);
    return Number.isFinite(n) && n >= min ? n : fallback;
  };
  const transport = text(raw.transport).toLowerCase();
  return {
    // A config that carries a server means to be used, so the line comes up
    // unless the config says otherwise in as many words.
    enabled: raw.enabled === undefined ? !!text(raw.server) : !!raw.enabled,
    server: text(raw.server),
    port: whole(raw.port, 5060, 1),
    transport: transport === 'tcp' ? 'tcp' : 'udp',
    domain: text(raw.domain),
    user: text(raw.user),
    authUser: text(raw.authUser),
    password: raw.password == null ? '' : String(raw.password),
    displayName: text(raw.displayName),
    register: raw.register !== false,
    expires: whole(raw.expires, 300, 30),
  };
}

// decodeSipParam reads the JSON back out of the parameter. base64url is base64
// with two of its characters swapped for ones a URL leaves alone and the
// padding dropped, so both go back before the browser will look at it.
function decodeSipParam(param) {
  const b64 = param.replace(/-/g, '+').replace(/_/g, '/');
  const bin = atob(b64 + '='.repeat((4 - b64.length % 4) % 4));
  const bytes = Uint8Array.from(bin, (c) => c.charCodeAt(0));
  return JSON.parse(new TextDecoder().decode(bytes));
}

// applyUrlConfig takes the account out of the URL and puts it where a typed
// one would have gone. It runs before the socket is open, so the server hears
// about it on the hello like any other account.
function applyUrlConfig() {
  const url = new URL(location.href);
  const param = url.searchParams.get(SIP_PARAM);
  if (param === null) return;

  // The password has been read, so it leaves the address bar before anything
  // can copy it, share it, or leave it standing in the history.
  url.searchParams.delete(SIP_PARAM);
  history.replaceState(null, '', url.pathname + url.search + url.hash);

  let raw;
  try {
    raw = decodeSipParam(param);
  } catch (e) {
    err('line: the account in the url is not base64url encoded json');
    return;
  }
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
    err('line: the account in the url is not a json object');
    return;
  }

  sipSettings = sanitizeSip(raw);
  saveSip();
  log('line: taken from the url: ' + (sipSettings.enabled
    ? sipSettings.user + '@' + (sipSettings.domain || sipSettings.server)
    : 'switched off'));
}

// sendPushEndpoint names this browser's subscription to the server. It goes
// over the call's own socket rather than with the subscription, because it is
// about this connection rather than about the room: the server needs to know
// which of a room's subscriptions belongs to the party it is talking to.
function sendPushEndpoint() {
  if (!pushSub) return;
  send({ type: 'push', endpoint: pushSub.endpoint });
}

// sendSipConfig hands the account to the server, which is the only way it can
// log in for us. It goes over the same socket the call does.
function sendSipConfig() {
  if (!sock || sock.readyState !== WebSocket.OPEN) return;
  send({ type: 'sip-configure', sip: sipSettings });
}

// peerLabel is who the other party is, preferring the name a telephone network
// supplied over the anonymous id a browser gets.
function peerLabel() {
  if (callerName && callerNumber) return callerName + ' (' + callerNumber + ')';
  return callerName || callerNumber || peerId || 'nobody';
}

// lineActive reports whether the telephone line can actually carry a call.
// A line that was told not to register never reaches "registered": it settles
// on "off" once the transport is up, and that is as ready as it gets.
function lineActive() {
  if (!sipSettings.enabled) return false;
  const s = (sipStatus && sipStatus.state) || '';
  return s === 'registered' || (!sipSettings.register && s === 'off');
}

// renderLine draws the badge that says where the line stands, which is the
// only part of the telephone that is worth screen space when it is idle.
function renderLine() {
  const chip = $('line-chip');
  const notice = $('line-error');
  if (!chip) return;
  if (!sipSettings.enabled) {
    chip.hidden = true;
    notice.hidden = true;
    return;
  }
  chip.hidden = false;

  const s = sipStatus || {};
  let cls = 'work';
  let label = s.state || 'connecting';
  switch (s.state) {
    case 'registered':
      cls = 'on';
      label = s.account || 'registered';
      break;
    case 'off':
      cls = '';
      label = sipSettings.register ? 'line off' : 'outbound only';
      break;
    case 'failed':
      cls = 'bad';
      label = 'line failed';
      break;
    case 'registering':
      label = 'registering';
      break;
    case 'connecting':
      label = 'connecting';
      break;
  }
  chip.className = 'chip ' + cls;
  $('line-chip-text').textContent = label;
  chip.title = [s.account, s.server, s.transport, s.detail]
    .filter(Boolean).join(' — ') || 'telephone line';

  // A refused registration is nearly always a wrong password, and the chip is
  // too small to say so. Put what the registrar answered on the page itself,
  // where it is read, and let it lead back to the form that caused it.
  const failed = s.state === 'failed';
  notice.hidden = !failed;
  if (failed) {
    $('line-error-text').textContent =
      'the telephone line was refused: ' + (s.detail || 'registration failed');
  }
}

// fillSettings puts the stored account into the form.
function fillSettings() {
  $('sip-enabled').checked = !!sipSettings.enabled;
  $('sip-server').value = sipSettings.server || '';
  $('sip-port').value = sipSettings.port || '';
  $('sip-transport').value = sipSettings.transport || 'udp';
  $('sip-expires').value = sipSettings.expires || '';
  $('sip-user').value = sipSettings.user || '';
  $('sip-password').value = sipSettings.password || '';
  $('sip-domain').value = sipSettings.domain || '';
  $('sip-authuser').value = sipSettings.authUser || '';
  $('sip-name').value = sipSettings.displayName || '';
  $('sip-register').checked = sipSettings.register !== false;

  const s = sipStatus || {};
  const state = $('settings-state');
  if (!sipSettings.enabled) {
    state.textContent = 'This phone can register with a SIP server and answer the calls ' +
      'that arrive on it, the way a desk phone does.';
  } else if (s.detail) {
    state.textContent = s.state + ': ' + s.detail;
  } else {
    state.textContent = s.state || 'connecting';
  }
}

// readSettings takes the form back into the stored account.
function readSettings() {
  const port = parseInt($('sip-port').value, 10);
  const expires = parseInt($('sip-expires').value, 10);
  return {
    enabled: $('sip-enabled').checked,
    server: $('sip-server').value.trim(),
    port: Number.isFinite(port) && port > 0 ? port : 5060,
    transport: $('sip-transport').value,
    domain: $('sip-domain').value.trim(),
    user: $('sip-user').value.trim(),
    authUser: $('sip-authuser').value.trim(),
    password: $('sip-password').value,
    displayName: $('sip-name').value.trim(),
    register: $('sip-register').checked,
    expires: Number.isFinite(expires) && expires >= 30 ? expires : 300,
  };
}

function openSettings() {
  fillSettings();
  renderPush();
  $('settings').hidden = false;
}

function applySettings() {
  sipSettings = readSettings();
  saveSip();
  $('settings').hidden = true;
  render();
  if (!sock || sock.readyState !== WebSocket.OPEN) {
    err('line: not connected to the server, the account will go over on the next connection');
    return;
  }
  sendSipConfig();
  log(sipSettings.enabled
    ? 'line: registering ' + sipSettings.user + '@' +
      (sipSettings.domain || sipSettings.server) + ' over ' + sipSettings.transport.toUpperCase()
    : 'line: switched off');
}

function forgetSettings() {
  sipSettings = { ...BLANK_SIP };
  try {
    localStorage.removeItem(SIP_KEY);
  } catch (e) { /* nothing stored is the state we wanted anyway */ }
  sipStatus = { state: 'off' };
  fillSettings();
  render();
  sendSipConfig(); // an empty account tells the server to let the line go
  log('line: the credentials have been forgotten');
}

// -------------------------------------------------------------- the keypad --

// The letters are what a telephone has printed on it. They do nothing, and
// leaving them off makes the thing look like a calculator.
const PAD_KEYS = [
  ['1', ''], ['2', 'ABC'], ['3', 'DEF'],
  ['4', 'GHI'], ['5', 'JKL'], ['6', 'MNO'],
  ['7', 'PQRS'], ['8', 'TUV'], ['9', 'WXYZ'],
  ['*', ''], ['0', '+'], ['#', ''],
];

function buildPad() {
  const pad = $('pad');
  pad.textContent = '';
  for (const [digit, letters] of PAD_KEYS) {
    const b = document.createElement('button');
    b.append(document.createTextNode(digit));
    const i = document.createElement('i');
    i.textContent = letters;
    b.append(i);

    // Holding zero types a plus, which is how every phone does it and the
    // only way to reach a country code on a keypad this size.
    let held = null;
    const press = () => {
      if (digit === '0') {
        held = setTimeout(() => { held = null; pressKey('+'); }, 500);
        return;
      }
      pressKey(digit);
    };
    b.onpointerdown = press;
    b.onpointerup = () => {
      if (held) {
        clearTimeout(held);
        held = null;
        pressKey('0');
      }
    };
    b.onpointercancel = () => { clearTimeout(held); held = null; };
    b.disabled = !lineActive();
    pad.append(b);
  }
}

// pressKey is a digit going somewhere: into the number being dialled, or down
// the line as a tone if there is already a call to send it on.
function pressKey(digit) {
  // A disabled button still reports a pointer going down on it, so a dead pad
  // has to say no here rather than leave it to the browser.
  if (!lineActive()) return;
  if (state === 'live' && peerId) {
    send({ type: 'sip-digits', digits: digit });
    log('keypad: sent ' + digit);
    return;
  }
  if (dialNumber.length >= 32) return;
  setDial(dialNumber + digit);
}

// setDial is the one way the number changes. The field, the pad and the status
// line all have to agree about what the green key is going to ring.
function setDial(next) {
  dialNumber = next.slice(0, 32);
  paintDial();
  render();
}

function paintDial() {
  // Writing the same string back would move the caret out from under the
  // person typing, so only write when it has actually changed.
  const box = $('dial-input');
  if (box.value !== dialNumber) box.value = dialNumber;
}

// dialOut places a call over the telephone line. The microphone has to be
// running before the call goes out, both because there would otherwise be
// nothing to send and because building the audio graph inside the click is
// what keeps the autoplay policy out of the way.
async function dialOut() {
  const target = dialNumber.trim();
  if (!target) return;
  if (!sipSettings.enabled) {
    err('line: there is no telephone line configured, tap the badge first');
    return;
  }
  if (state !== 'live') {
    await pickUp();
    if (state !== 'live') return; // the microphone was refused
  }
  callerNumber = target;
  callerName = '';
  send({ type: 'sip-dial', target });
  // The number has gone to the call, so the pad is clear for the next one
  // rather than quietly prefixing it with this one.
  setDial('');
  log('line: dialling ' + target);
}

// -------------------------------------------------------------------- boot --

function wireControls() {
  $('call').onclick = onCallKey;
  $('mute').onclick = toggleMute;

  $('speaker').onclick = async () => {
    const panel = $('devices');
    if (panel.hidden) await refreshOutputs();
    panel.hidden = !panel.hidden;
  };

  // Whichever badge the header is showing is the way to the account behind
  // it, which is the only place either of them comes from.
  $('line-chip').onclick = openSettings;
  $('role').onclick = openSettings;
  $('line-error').onclick = openSettings;

  const box = $('dial-input');
  box.oninput = () => {
    // Only what a telephone can dial gets in, however it was pasted.
    setDial(box.value.replace(/[^0-9*#+]/g, ''));
  };
  box.onkeydown = (e) => {
    if (e.key !== 'Enter') return;
    e.preventDefault();
    onCallKey();
  };
  $('settings-x').onclick = () => { $('settings').hidden = true; };
  $('push-test').onclick = testPush;

  // A new call, which the app has no other way to reach: it opens on the last
  // one and an installed app has no address bar to type /new into.
  $('new-room').onclick = () => {
    if (state === 'live') return;
    log('call: leaving this one for a new call url');
    location.href = '/new';
  };
  $('push-warn').onclick = openSettings;
  $('sip-save').onclick = applySettings;
  $('sip-forget').onclick = forgetSettings;

  $('dial-back').onclick = () => setDial(dialNumber.slice(0, -1));

  $('copy').onclick = async () => {
    try {
      await navigator.clipboard.writeText(location.href);
      // The key is an icon now, so the tick is what says it worked.
      $('copy').classList.add('done');
      setTimeout(() => $('copy').classList.remove('done'), 1200);
    } catch (e) {
      err('could not copy the url: ' + e.message);
    }
  };

  // A wake lock is dropped whenever the page is hidden, so take it again.
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible' && state === 'live') keepScreenAwake();
  });

  window.addEventListener('pointerdown', primeRinger);
  window.addEventListener('keydown', primeRinger);
  window.addEventListener('pointerdown', askPush);
  window.addEventListener('keydown', askPush);

  window.addEventListener('keydown', (e) => {
    const tag = e.target.tagName;
    // Typing into the settings form is typing, not dialling.
    if (tag === 'INPUT' || tag === 'SELECT' || tag === 'TEXTAREA') return;
    // Leave the browser's own shortcuts alone.
    if (e.metaKey || e.ctrlKey || e.altKey) return;

    if (e.key === 'Escape') {
      $('settings').hidden = true;
      return;
    }
    if (e.key === 'm' || e.key === 'M') { toggleMute(); return; }

    // The number keys dial. A telephone with a keyboard in front of it should
    // let you use the keyboard, and the pad it is typing into is on the page
    // whether or not anything has focus. Note that a button keeps focus after
    // it is clicked: refusing keys while one has it would mean the keyboard
    // stopped working the moment you touched a key with the mouse.
    if (/^[0-9*#+]$/.test(e.key)) {
      if (!$('settings').hidden) return;
      if (!lineActive()) return;
      pressKey(e.key);
      e.preventDefault();
      return;
    }
    if (!lineActive() || state === 'live') return;
    if (e.key === 'Backspace') {
      setDial(dialNumber.slice(0, -1));
      e.preventDefault();
      return;
    }
    // Enter on a focused button is that button being pressed, and the browser
    // is about to do it.
    if (e.key === 'Enter' && tag !== 'BUTTON') dialOut();
  });

  window.addEventListener('beforeunload', () => {
    if (sock) sock.close(1000, 'page closed');
  });
}

async function boot() {
  $('dial-input').placeholder = ROOM;

  wireControls();
  claimRoom();
  applyUrlConfig();
  buildPad();
  renderLine();
  startTimer();
  startStats();
  startEchoProbe();
  requestAnimationFrame(paintMeters);

  // Which build answered. It is the first thing to look at when a change does
  // not seem to have arrived, and it distinguishes a stale server from a stale
  // browser without anybody having to guess which.
  fetch('/api/version')
    .then((r) => r.json())
    .then((v) => log('build: assets ' + v.build +
      (v.revision ? ' from ' + v.revision : '') +
      (v.push ? '' : ', notifications off')))
    .catch(() => log('build: this server does not say which one it is'));

  log('websocket-audio-server: two party opus over a websocket');
  log('room: ' + ROOM + '  session: ' + SESSION);
  log('share this url with the other party: ', null, location.href);

  const checks = [
    probe('secure context', window.isSecureContext),
    probe('AudioContext', typeof AudioContext !== 'undefined'),
    probe('AudioWorklet', typeof AudioWorkletNode !== 'undefined'),
    probe('mediaDevices.getUserMedia', !!(navigator.mediaDevices && navigator.mediaDevices.getUserMedia)),
    probe('WebCodecs AudioEncoder', typeof AudioEncoder !== 'undefined'),
    probe('WebCodecs AudioDecoder', typeof AudioDecoder !== 'undefined'),
  ];
  // Not required for a call, so it is reported rather than demanded: without
  // it a handset plays the call through its loudspeaker and there is nothing
  // the page can do about that.
  probe('audio session (earpiece routing)', !!navigator.audioSession);
  if (checks.includes(false)) {
    err('panic: this browser is missing what the call needs');
    if (!window.isSecureContext) {
      err('hint: a microphone needs https, or localhost');
    }
    if (typeof AudioEncoder === 'undefined' || typeof AudioDecoder === 'undefined') {
      err('hint: WebCodecs is missing, which is what encodes and decodes the opus');
      err('hint: Chrome and Edge have it everywhere; Firefox has it on the desktop');
      err('hint: from 130, and Firefox on Android has trailed the desktop here');
    }
    log('agent: ' + navigator.userAgent);
    stateError = 'browser not supported';
    setState('error');
    return;
  }

  // Notifications settle themselves alongside everything else: nothing about
  // making a call waits on them, and a browser that has none still works.
  initPush().catch((e) => err('push: ' + e.message));

  showRingGate();
  await armRinger();

  try {
    if (!await dial()) {
      err('panic: this call already has two parties, open a new url');
      stateError = 'the call is full';
      setState('error');
      return;
    }
  } catch (e) {
    err('panic: could not reach the server: ' + e.message);
    stateError = 'no connection to the server';
    setState('error');
    return;
  }

  setState('idle');
  log('call: press the green key to pick up');
}

boot().catch((e) => {
  err('panic: ' + (e && e.message ? e.message : e));
  stateError = 'startup failed';
  setState('error');
});
