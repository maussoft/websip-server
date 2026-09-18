'use strict';

// The telephone. One socket to the server carries the accounts up, the
// registrations and the SIP log back down, and the audio of the one call this
// handset can be on. There is no second browser anywhere in this program: a
// call is always between this page and a telephone network.

const BOOT = performance.now();
const $ = (id) => document.getElementById(id);
const logEl = $('debug');
const sinkEl = $('sink');

// DEBUG puts the log on the page. Without it there is nothing to read here and
// nothing kept: what a person needs in the ordinary case is on the accounts
// screen, which says what each line is doing and why. This is for the case
// where that is not enough, and then what is wanted is everything, including
// every SIP message either way.
const DEBUG = new URLSearchParams(location.search).get('debug') === '1';

function randomHex(chars) {
  const bytes = new Uint8Array(chars / 2);
  crypto.getRandomValues(bytes);
  return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
}

// PHONE is which telephone this browser is. It is generated here, kept here,
// and never appears in the address bar: there is one URL for the app and
// nothing in it, so there is nothing to share, bookmark, or read over
// somebody's shoulder. The server takes it as the name of a phone and as the
// only credential for one, which is why it is 128 bits rather than a counter.
const PHONE_KEY = 'websip-server.phone';
const PHONE = (() => {
  try {
    const stored = localStorage.getItem(PHONE_KEY);
    if (stored && /^[0-9a-f]{16,64}$/.test(stored)) return stored;
    const fresh = randomHex(32);
    localStorage.setItem(PHONE_KEY, fresh);
    return fresh;
  } catch (e) {
    // Private mode, or storage switched off. The telephone works for as long
    // as the page is open and is a different one next time, which is a worse
    // telephone but still a telephone.
    return randomHex(32);
  }
})();

// ---------------------------------------------------------------- console --

function stamp() {
  const t = (performance.now() - BOOT) / 1000;
  return '[' + t.toFixed(3).padStart(8, ' ') + ']';
}

// Long calls print thousands of lines, and a log nobody will scroll back that
// far into is not worth the memory.
const LOG_LINES = 600;

function log(msg, cls, block) {
  if (!DEBUG) return;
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
  // A SIP message is many lines and wants to read as one block under its own
  // heading rather than being folded into it.
  if (block) {
    const body = document.createElement('span');
    body.className = 'msg ' + (cls === 'tx' || cls === 'rx' ? cls : '');
    body.textContent = block;
    line.append(body);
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

// What the server told this page to encode.
let audio = { sampleRate: 48000, channels: 1, frameMs: 20, bitrate: 16000 };
let frameSize = 960;
let frameUs = 20000;
let maxAccounts = 10;

let booted = false;      // the browser has everything a call needs
let bootError = '';
let connected = false;

let ctx, stream, micTrack, sock;
let encoder, decoder, decoderConfig;
let captureNode, playbackNode, silentSink, sourceNode, streamDest;

// The call, as the server reports it: idle, incoming, calling, ringing, early
// or up. The page never invents a state of its own, because the call belongs
// to the telephone network and this end only asks.
let call = { state: 'idle' };
let audioUp = false;
let muted = false;
let callStart = 0;
let hungUpHere = false;  // this end put the handset down, so no busy tone

let txSeq = 0, txPackets = 0, txBytes = 0;
let rxPackets = 0, rxBytes = 0, rxLost = 0, rxTs = 0, lastSeq = null;
let queued = 0, underruns = 0, shed = 0, dropped = 0, sawFirstPacket = false;
let gapTs = new Set(); // decoder timestamps whose packet followed a loss
let txStalled = 0;     // packets dropped because the socket was backed up
let micTs = 0;

let reconnectDelay = 1000;
let reconnectTimer = null;
let stopped = false;

let outputApi = null;  // 'context', 'element', or null
let outputs = [];
let currentSink = '';

let txLevel = 0, rxLevel = 0, txShown = 0, rxShown = 0;

// The codec on the wire. Opus until a call says otherwise, which it usually
// does: most of the telephone network speaks G.711 and nothing else.
let codec = 'opus';
let narrowband = null;

// The accounts, as the server last reported them, and the text they were read
// from. The text is this browser's, the states are the server's.
let accounts = [];
let dialFrom = '';   // the account id the dialer is pointed at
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
let busyUntil = 0;
let busyTimer = null;

// ----------------------------------------------------------------- ringing --

// Two cadences, both at 425 Hz, the European tone. Ringback is the slow pulse
// the caller hears while the far phone is ringing; incoming is the double ring
// the called party hears.
const CADENCE = {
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

function busyActive() {
  return busyUntil > 0 && performance.now() < busyUntil;
}

// BUSY_MS is how long the busy tone beeps after a call ends at the far end. It
// is short on purpose: it is an explanation, not a punishment, and the line
// has to be free again quickly because the other party may well be calling
// straight back.
const BUSY_MS = 3000;

function startBusy() {
  busyUntil = performance.now() + BUSY_MS;
  if (busyTimer) clearTimeout(busyTimer);
  busyTimer = setTimeout(() => {
    busyTimer = null;
    busyUntil = 0;
    render();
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
//
// It fails by hanging, which is the part worth knowing. resume() on a page
// that has had no gesture does not reject and does not resolve: it returns a
// promise that simply waits, in some browsers for ever, until somebody
// interacts with the page. Anything that awaited it would be waiting for a
// click too, so this waits a moment and then answers honestly. The context
// still comes up on its own the moment the gesture arrives, and primeRinger
// is what starts the tone when it does.
const RESUME_WAIT = 250;

async function ensureRingCtx() {
  if (!ringCtx) ringCtx = new AudioContext();
  if (ringCtx.state === 'suspended') {
    try {
      await Promise.race([
        ringCtx.resume(),
        new Promise((done) => setTimeout(done, RESUME_WAIT)),
      ]);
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
    document.title = lit ? '☎ INCOMING CALL' : 'telephone';
  }, 800);
}

function stopTitleFlash() {
  if (titleTimer) {
    clearInterval(titleTimer);
    titleTimer = null;
  }
  document.title = 'telephone';
}

function updateRinging() {
  let want = null;
  if (call.state === 'incoming') want = 'incoming';
  else if (busyActive()) want = 'busy';
  else if (call.state === 'calling' || call.state === 'ringing') want = 'ringback';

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
      log('ringer: busy tone, the call ended at the other end');
    }
    return;
  }
  if (want === 'ringback') {
    // The caller just clicked to dial, so the call context is running.
    if (ctx) {
      startTone(ctx, 'ringback');
      log('ringer: ringback, waiting for the far end to answer');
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
    log('ringer: a call is coming in');
  });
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
// It is what turns a page into a telephone. The server keeps the accounts
// registered after the page has closed, so a call still arrives; this is how
// somebody gets told that one has.

let swReg = null;
let pushSub = null;
let pushReady = false;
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
    renderPushWarning();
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
    renderPushWarning();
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
      // subscription for it and stop keeping accounts registered on its behalf.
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
  renderPushWarning();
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
    renderPushWarning();
    return;
  }
  try {
    await arrangePush();
    ok('push: this phone will ring with the page closed');
  } catch (e) {
    pushDetail = e.message;
    err('push: could not arrange notifications: ' + e.message);
  }
  renderPushWarning();
}

// arrangePush subscribes, if this browser has not already, and tells the
// server which telephone the subscription is for.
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
    body: JSON.stringify({ phone: PHONE, subscription: sub.toJSON() }),
  });
  if (!sent.ok) throw new Error('the server refused the subscription');

  // The worker is told which telephone this is as well, because it is the one
  // still around when the browser decides to replace the subscription with
  // nothing open.
  if (swReg.active) swReg.active.postMessage({ type: 'push-phone', phone: PHONE });
  pushReady = true;
  pushDetail = '';
  log('push: subscribed through ' + serviceOf(sub.endpoint));
}

// dropPush tells the server to stop. It is what a browser that has had its
// permission taken away owes the server, which would otherwise hold accounts
// registered in order to notify something that can never be notified.
async function dropPush() {
  const sub = pushSub || (swReg && await swReg.pushManager.getSubscription());
  pushReady = false;
  if (!sub) return;
  await fetch('/api/push/unsubscribe', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ phone: PHONE, endpoint: sub.endpoint }),
  });
  if (swReg && swReg.active) swReg.active.postMessage({ type: 'push-forget' });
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
  log('push: sending a test notification');
  try {
    const res = await fetch('/api/push/test', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ phone: PHONE }),
    });
    if (!res.ok) throw new Error('the server answered ' + res.status);
    const { tried } = await res.json();
    if (!tried || !tried.length) {
      pushDetail = 'the server has no subscription for this telephone, so nothing was sent';
      err('push: the server has nothing to send to');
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
  renderPushWarning();
}

// renderPushWarning is the line on the page itself, for the case that has no
// symptom until it is too late: a telephone that works while you are looking
// at it and goes quiet the moment the page is closed. It says so while the
// phone is still in your hand rather than after the call was missed.
function renderPushWarning() {
  const warn = $('push-warn');
  if (!warn) return;
  const expectingCalls = accounts.some((a) => a.state === 'registered' || a.state === 'registering');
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
      : pushDetail
        ? pushDetail + ' Tap to send a test.'
        : 'Calls will only arrive while this page is open, until notifications ' +
          'are arranged. Tap to send a test.';
}

// onWorkerMessage is a push the worker turned into a notification. It is also
// the news that a call is waiting, which a page whose socket died while it was
// in the background would otherwise be the last to hear.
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
  if (call.state === 'incoming') {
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
  log('ringer: the opening screen is asking for the click that lifts this');
}

// primeRinger arms the ringer on the first interaction of any kind, so a call
// arriving later can actually be heard.
function primeRinger() {
  ensureRingCtx().then((ready) => {
    if (ready && ringWanted === 'incoming' && ringOsc.length === 0) {
      startTone(ringCtx, 'incoming');
      log('ringer: released by your click, ringing now');
    }
  });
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

// --------------------------------------------------------------- rendering --

// stateOf maps an account's state to the three colours a person reads without
// having to know any of the words behind them.
function stateOf(a) {
  if (a.enabled === false) return '';
  switch (a.state) {
    case 'registered':
    case 'outbound':
      return 'on';
    case 'registering':
      return 'work';
    case 'failed':
    case 'unreadable':
      return 'bad';
    default:
      return '';
  }
}

// usable reports whether an account can carry a call out.
function usable(a) {
  return a.enabled !== false && (a.state === 'registered' || a.state === 'outbound');
}

function dialable() {
  return connected && accounts.some(usable);
}

// currentAccount is the line the dialer is pointed at.
function currentAccount() {
  return accounts.find((a) => a.id === dialFrom && usable(a)) ||
    accounts.find(usable) || null;
}

function renderAccounts() {
  // The badge in the header: the worst thing any account is doing, because
  // that is the one worth a person's attention.
  const chip = $('lines-chip');
  const text = $('lines-chip-text');
  const up = accounts.filter(usable).length;
  const bad = accounts.filter((a) => stateOf(a) === 'bad').length;
  const busy = accounts.filter((a) => stateOf(a) === 'work').length;
  let cls = '';
  let label = 'no accounts';
  if (accounts.length === 0) {
    label = 'add an account';
  } else if (bad) {
    cls = 'bad';
    label = bad + (bad === 1 ? ' account failed' : ' accounts failed');
  } else if (busy) {
    cls = 'work';
    label = 'registering';
  } else if (up) {
    cls = 'on';
    label = up === 1 ? accounts.find(usable).name : up + ' lines';
  }
  chip.className = 'chip ' + cls;
  text.textContent = label;

  // The rows on the opening screen: one per line of the configuration.
  const list = $('account-list');
  list.textContent = '';
  for (const a of accounts) {
    const off = a.enabled === false;
    const row = document.createElement('div');
    row.className = 'line ' + stateOf(a) + (off ? ' off' : '');

    const dot = document.createElement('i');

    // The body opens the line it was read from; the switch beside it is a
    // control of its own and must not open anything.
    const body = document.createElement('div');
    const name = document.createElement('b');
    name.textContent = a.name || ('line ' + a.line);
    if (a.shared) {
      // Somebody who did not expect to be sharing a line should be able to
      // see that they are.
      const badge = document.createElement('span');
      badge.className = 'shared';
      badge.textContent = 'on ' + a.shared + ' phones';
      name.append(badge);
    }
    const under = document.createElement('small');
    under.textContent = a.address ? a.address + ' \u2014 ' + a.server : a.config;
    body.append(name, under);
    if (a.detail) {
      const why = document.createElement('small');
      const em = document.createElement('em');
      em.textContent = off ? a.detail : a.state + ': ' + a.detail;
      why.append(em);
      body.append(why);
    }
    if (a.warnings && a.warnings.length) {
      const ignored = document.createElement('small');
      ignored.textContent = 'ignored: ' + a.warnings.join(', ');
      body.append(ignored);
    }
    body.onclick = () => openEditor(a);

    row.append(dot, body);
    // A line that could not be read has nothing to switch on.
    if (a.state !== 'unreadable') {
      const sw = document.createElement('button');
      sw.className = 'sw';
      sw.setAttribute('role', 'switch');
      sw.setAttribute('aria-checked', String(!off));
      sw.title = off ? 'use this account on this phone' : 'stop using it on this phone';
      sw.setAttribute('aria-label', sw.title);
      sw.onclick = () => switchAccount(a, off);
      row.append(sw);
    }
    list.append(row);
  }
  $('account-empty').hidden = accounts.length > 0;

  // A refused registration is nearly always a wrong password, and the badge is
  // too small to say so. Put what the registrar answered on the page itself,
  // where it is read, and let it lead back to the line that caused it.
  const failed = accounts.find((a) => stateOf(a) === 'bad');
  $('line-error').hidden = !failed;
  if (failed) {
    $('line-error-text').textContent = (failed.name || 'an account') + ': ' +
      (failed.detail || 'registration failed');
  }

  renderPicker();
  renderGateLead();
}

// renderPicker keeps the dialer's choice of line in step with the accounts,
// remembering the one that was picked wherever it has moved to.
function renderPicker() {
  const pick = $('account-pick');
  const options = accounts.filter(usable);
  const wanted = dialFrom;
  pick.textContent = '';
  for (const a of options) {
    const o = document.createElement('option');
    o.value = a.id;
    o.textContent = 'from: ' + a.name;
    pick.append(o);
  }
  if (options.some((a) => a.id === wanted)) pick.value = wanted;
  else if (options.length) dialFrom = pick.value = options[0].id;
  else dialFrom = '';
  // With one line there is nothing to choose, and a control with one choice in
  // it is a control in the way. With none there is nothing to choose either,
  // and the status line is already saying so.
  pick.hidden = options.length < 2;
}

function renderGateLead() {
  const lead = $('gate-lead');
  if (!accounts.length) {
    lead.textContent = 'This telephone has no accounts yet. Add one and it can be rung.';
    return;
  }
  const bad = accounts.filter((a) => stateOf(a) === 'bad').length;
  const busy = accounts.filter((a) => stateOf(a) === 'work').length;
  const up = accounts.filter(usable).length;
  if (busy) {
    lead.textContent = 'Registering ' + accounts.length +
      (accounts.length === 1 ? ' account.' : ' accounts.');
  } else if (bad) {
    lead.textContent = bad + (bad === 1 ? ' account is not working.' : ' accounts are not working.') +
      ' Tap one to see what the server said.';
  } else if (up) {
    lead.textContent = up === 1 ? 'One line, ready.' : up + ' lines, ready.';
  } else {
    lead.textContent = 'None of these accounts is up.';
  }
}

// callLabel is who is on the other end of the call, as far as anybody here
// knows.
function callLabel() {
  if (call.name && call.number) return call.name + ' (' + call.number + ')';
  return call.name || call.number || 'the far end';
}

function render() {
  const status = $('status');
  const key = $('call');

  let cls = 'idle';
  let msg = '';
  if (!booted) {
    cls = 'error';
    msg = bootError || 'starting';
  } else if (!connected) {
    cls = 'ended';
    msg = 'not connected to the server';
  } else {
    switch (call.state) {
      case 'idle':
        if (busyActive()) { cls = 'ended'; msg = 'the call ended'; }
        else if (!accounts.length) msg = 'add an account to make a call';
        else if (!dialable()) msg = 'waiting for a line to come up';
        else if (dialNumber.trim()) msg = 'press the green key to call: ' + dialNumber.trim();
        else msg = 'ready';
        break;
      case 'incoming':
        cls = 'ringing';
        msg = 'incoming on ' + (call.label || 'a line') + ': ' + callLabel();
        break;
      case 'calling':
        cls = 'ringing';
        msg = 'calling ' + callLabel();
        break;
      case 'ringing':
        cls = 'ringing';
        msg = 'ringing ' + callLabel();
        break;
      case 'early':
        cls = 'ringing';
        msg = 'connecting: ' + callLabel();
        break;
      case 'up':
        cls = 'live';
        msg = 'connected to ' + callLabel() + (call.codec ? ' — ' + call.codec : '');
        break;
    }
  }
  status.className = 'status ' + cls;
  $('status-text').textContent = msg;

  // The microphone being live is part of this: a dial that has gone out and
  // not been answered yet is still a call to be able to give up on, and the
  // key that gives it up is the red one.
  const onCall = call.state !== 'idle' || audioUp;
  const answering = call.state === 'incoming';
  key.className = 'key big ' + (onCall && !answering ? 'hangup' : 'answer') +
    (answering ? ' ring' : '');
  key.title = answering ? 'answer' : onCall ? 'hang up' : 'call';
  key.disabled = !booted || (!onCall && !dialable());

  $('mute').disabled = call.state !== 'up';
  $('mute').classList.toggle('on', muted);

  // Which line the call goes out on is settled the moment it goes out, so the
  // picker is frozen for as long as there is a call. It belongs here and not
  // with the rest of the picker, because an ending call is heard here: the
  // accounts have not changed, so nothing would redraw the picker.
  $('account-pick').disabled = call.state !== 'idle';

  // The pad dials numbers and, once a call is up, sends the tones an IVR asks
  // for. Without a line there is nowhere for a digit to go.
  const canType = dialable() && call.state === 'idle';
  $('number').disabled = !canType;
  $('back').disabled = !canType;
  for (const b of $('pad').children) b.disabled = !dialable();
  if (!dialable() && dialNumber) { dialNumber = ''; paintDial(); }

  $('speaker').disabled = call.state !== 'up' || !outputApi;
  if (call.state !== 'up') $('devices').hidden = true;

  renderPushWarning();
  updateRinging();
  hushNotification();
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
//
// There is no round trip in it. A telephone call has no second browser to
// bounce a timestamp off, and the network on the far side of the SIP server is
// not this program's to measure; what is left is what happens here, which is
// the part that can actually be acted on.
function latencyParts() {
  const buffer = queued * audio.frameMs;  // audio waiting in the jitter buffer
  const frame = audio.frameMs;            // gathered before encoding can start
  const output = ctx ? (ctx.outputLatency || ctx.baseLatency || 0) * 1000 : 0;
  return { buffer, frame, output, total: buffer + frame + output };
}

// discardedShare is the fraction of the far end's audio that never reached the
// ear: lost on the way, shed to give delay back, or dropped because it arrived
// too late to be worth playing.
function discardedShare() {
  const gone = rxLost + shed + dropped;
  const expected = rxPackets + rxLost;
  if (expected <= 0) return null;
  return gone / expected;
}

// grade colours a figure the way a call feels: comfortable, noticeable, bad.
function grade(el, value, fair, poor) {
  el.classList.remove('good', 'fair', 'poor');
  el.classList.add(value >= poor ? 'poor' : value >= fair ? 'fair' : 'good');
}

function paintFigures() {
  const latency = $('fig-latency');
  const buffer = $('fig-buffer');
  const lost = $('fig-lost');

  if (call.state !== 'up' && call.state !== 'early') {
    for (const el of [latency, buffer, lost]) {
      el.textContent = '—';
      el.classList.remove('good', 'fair', 'poor');
    }
    return;
  }

  const p = latencyParts();
  latency.textContent = Math.round(p.total) + ' ms';
  grade(latency, p.total, 150, 300);

  buffer.textContent = Math.round(p.buffer) + ' ms';
  grade(buffer, p.buffer, 100, 200);

  const share = discardedShare();
  if (share === null) {
    lost.textContent = '—';
    lost.classList.remove('good', 'fair', 'poor');
  } else {
    lost.textContent = (share * 100).toFixed(1) + ' %';
    grade(lost, share * 100, 1, 5);
  }
}

function startTimer() {
  setInterval(() => {
    if (call.state !== 'up') {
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
// happens at the start of every call.
function resetDecoder() {
  rxTs = 0;
  lastSeq = null;
  sawFirstPacket = false;
  gapTs.clear();
  if (playbackNode) playbackNode.port.postMessage('reset');
  // The resampler carries the tail of the previous stream in its history, and
  // a new call has nothing to do with it.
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
    if (!e.data || !e.data.stat) return;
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
    if (e.data.dropped > dropped) {
      const lost = e.data.dropped - dropped;
      dropped = e.data.dropped;
      log('jitter: dropped ' + lost + ' frame(s) that arrived far too late');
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
// call turned out to be running on.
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
// it is, so the server never has to guess and neither side has to wait for a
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
// what the far end negotiated, which it only learns once the call is being set
// up. Nothing anywhere converts one codec into another: this end encodes what
// the far end asked for, and the server forwards the bytes.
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
    // How far forward this packet is, read as an unsigned step so the counter
    // wrapping at four billion is a step of one rather than a step backwards.
    const step = (seq - lastSeq) >>> 0;
    if (step === 0) return; // the same packet twice
    if (step > 0x7fffffff) {
      // It has arrived after its successor, and there is nowhere to put it:
      // the audio after it has already gone to the buffer, the decoder cannot
      // take a packet out of order, and the hole it left was counted as lost
      // when the packet after it turned up, so counting it again here would be
      // counting it twice. Unless it is a long way behind, in which case it is
      // not a late packet at all but the numbering starting again, and
      // refusing that is a call that never makes another sound.
      if (((lastSeq - seq) >>> 0) < 1000) return;
    } else {
      const gap = step - 1;
      // A large value means the numbering restarted rather than that a second
      // of speech went missing, so only count small forward gaps.
      if (gap > 0 && gap < 1000) {
        rxLost += gap;
        gapped = true;
      }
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

function onControl(msg) {
  switch (msg.type) {
    case 'hello':
      if (msg.audio) audio = msg.audio;
      if (msg.maxAccounts) maxAccounts = msg.maxAccounts;
      frameSize = Math.round(audio.sampleRate * audio.frameMs / 1000);
      frameUs = audio.frameMs * 1000;
      log('net: opus ' + audio.sampleRate + 'Hz ' + audio.channels + 'ch ' +
          audio.frameMs + 'ms ' + audio.bitrate + 'bps, up to ' + maxAccounts + ' accounts');
      if (!msg.push) log('net: this server has notifications switched off');
      // The server needs the accounts before it can register, and it holds
      // them in memory only, so they are handed over again on every visit and
      // on every reconnect.
      sendAccounts();
      break;
    case 'config':
      // The server has been given an account for this telephone by the
      // account service, and this is the only place it will ever be kept: the
      // server holds it while it is registering it and writes it nowhere.
      // Saving it first is what makes it survive the next reload; without
      // that, every visit would be handed a new number and abandon the last.
      saveConfig(msg.text);
      if ($('config') && !$('editor').hidden) $('config').value = configText;
      renderAccounts();
      ok('accounts: ' + (msg.note || 'this telephone was given an account'));
      break;
    case 'accounts':
      accounts = Array.isArray(msg.list) ? msg.list : [];
      for (const a of accounts) {
        const key = a.id + ':' + a.state + ':' + (a.detail || '');
        if (reported.get(a.id) === key) continue;
        reported.set(a.id, key);
        log('line: ' + (a.name || 'line ' + a.line) + ' — ' + a.state +
            (a.detail ? ': ' + a.detail : ''),
            stateOf(a) === 'bad' ? 'err' : stateOf(a) === 'on' ? 'ok' : null);
      }
      renderAccounts();
      render();
      break;
    case 'call':
      onCall(msg);
      break;
    case 'sip':
      addSipLines(msg.lines || []);
      break;
    case 'note':
      log('server: ' + msg.text, 'err');
      break;
  }
}

// reported remembers what has already been printed about each account, so a
// status repeated on every reconnect does not fill the log.
const reported = new Map();

// onCall is the whole of what this page knows about the call it is on. The
// server owns that state, because the telephone network does.
function onCall(msg) {
  const was = call.state;
  call = msg;

  if (msg.state !== 'idle') clearBusy();

  if (was === 'idle' && msg.state !== 'idle') {
    resetDecoder();
    rxPackets = rxLost = shed = dropped = underruns = 0;
    txPackets = txStalled = 0;
    hungUpHere = false;
  }
  if (msg.codec) setCodec(msg.codec);

  // A call that is carrying audio, on a page that is not carrying any: the
  // socket dropped, this page put the microphone and the graph down because
  // from here a dead socket is a dead call, and the server was still holding
  // the call when the page came back. It hands it over on the way in, and
  // nothing else is going to start the audio, because the click that normally
  // does is minutes in the past.
  if ((msg.state === 'up' || msg.state === 'early') && !audioUp) resumeAudio();

  switch (msg.state) {
    case 'incoming':
      log('call: incoming on ' + (msg.label || 'a line') + ' from ' + callLabel());
      break;
    case 'calling':
      log('call: dialling ' + (msg.number || ''));
      break;
    case 'ringing':
      log('call: the far end is ringing');
      break;
    case 'early':
      log('call: audio from the network, using it instead of our own ringback');
      break;
    case 'up':
      if (was !== 'up') {
        callStart = performance.now();
        ok('call: connected' + (msg.codec ? ' on ' + msg.codec : ''));
        keepScreenAwake();
      }
      break;
    case 'idle':
      // audioUp with no call was a dial that had gone out: a switch that
      // refuses a number answers before the page has been told anything else,
      // so the call never reaches a state of its own and this is the only
      // notice of it. Either way the microphone goes back.
      if (was !== 'idle' || audioUp) {
        log('call: ended' + (msg.detail ? ': ' + msg.detail : ''));
        stopAudio();
        // A call that ended at the far end gets the tone that says so. One
        // this handset put down does not: the person who did it knows.
        if (!hungUpHere) startBusy();
      }
      break;
  }
  render();
}

// connect opens the socket and resolves once the server has said hello.
function connect() {
  const url = (location.protocol === 'https:' ? 'wss://' : 'ws://') +
    location.host + '/ws?p=' + PHONE;
  log('net: connecting');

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
          connected = true;
          render();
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
      connected = false;
      // The call went with the socket, whatever it was doing.
      if (call.state !== 'idle') {
        call = { state: 'idle' };
        stopAudio();
      }
      // 4001 is this telephone being opened somewhere else. Two tabs fighting
      // over one set of registrations is worse than one tab that stops.
      if (e.code === 4001) {
        stopped = true;
        bootError = 'this telephone was opened in another window';
        booted = false;
        err('net: ' + bootError);
      }
      render();
      if (!greeted) {
        reject(new Error('closed before hello'));
        return;
      }
      if (stopped) return;
      scheduleReconnect();
    };
  });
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
      await connect();
      reconnectDelay = 1000;
      ok('net: reconnected');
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
  if (audioUp) return;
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
  audioUp = true;
  muted = false;
  micTs = 0;
  txSeq = 0;
}

function stopAudio() {
  if (!audioUp) return;
  audioUp = false;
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
  queued = 0;
  setCodec('opus');
}

// resumeAudio picks a call back up that never stopped, which is what a page
// finds after the socket under it dropped and came back.
//
// It is the one path to the microphone that no click asked for. That is
// allowed here because the person did click, to answer or to dial, and this is
// the same call they are still on; what changed underneath is a network. It is
// also the one path that can be refused, on a page that was reloaded rather
// than reconnected and so has no gesture behind it, and the call being visibly
// live with a line in the log saying the microphone would not open is a better
// place to be stuck than a call that is silent for no stated reason.
let resuming = false;
async function resumeAudio() {
  if (resuming || audioUp) return;
  resuming = true;
  log('call: this call is still up, opening the audio again');
  try {
    if (await bringUpAudio()) ok('call: audio is back');
  } finally {
    resuming = false;
  }
  render();
}

// bringUpAudio starts the microphone inside the click that asked for a call,
// which is what keeps the autoplay policy out of the way. It reports whether
// there is anything to talk with.
async function bringUpAudio() {
  try {
    await startAudio();
    return true;
  } catch (e) {
    err('call: ' + (e.name === 'NotAllowedError'
      ? 'the microphone was refused, and a call needs one'
      : e.message));
    stopAudio();
    return false;
  }
}

async function answerCall() {
  if (call.state !== 'incoming') return;
  $('call').disabled = true;
  log('call: answering');
  if (!await bringUpAudio()) {
    render();
    return;
  }
  send({ type: 'answer' });
  render();
}

async function placeCall() {
  const target = dialNumber.trim();
  if (!target) {
    log('call: type a number first');
    return;
  }
  const from = currentAccount();
  if (!from) {
    err('call: none of the accounts is up, so there is no line to call on');
    return;
  }
  $('call').disabled = true;
  if (!await bringUpAudio()) {
    render();
    return;
  }
  send({ type: 'dial', account: from.id, target });
  log('call: dialling ' + target + ' from ' + from.name);
  // The number has gone to the call, so the field is clear for the next one
  // rather than quietly prefixing it with this one.
  setDial('');
  render();
}

function hangUp() {
  hungUpHere = true;
  log('call: hanging up');
  send({ type: 'hangup' });
  stopAudio();
  call = { state: 'idle' };
  render();
}

function onCallKey() {
  if (call.state === 'incoming') return answerCall();
  // audioUp with no call is a dial that went out and has not come back yet.
  // Pressing the key again gives it up rather than starting another one.
  if (call.state !== 'idle' || audioUp) return hangUp();
  return placeCall();
}

function toggleMute() {
  if (call.state !== 'up') return;
  muted = !muted;
  if (micTrack) micTrack.enabled = !muted;
  send({ type: 'mute', muted });
  log('mic: ' + (muted ? 'muted' : 'live'));
  render();
}

// ------------------------------------------------------------------- stats --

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
    const share = discardedShare();
    log('lat: about ' + Math.round(p.total) + 'ms mouth to ear = jitter ' +
        Math.round(p.buffer) + ' + frame ' + Math.round(p.frame) +
        ' + output ' + Math.round(p.output));
    log('stat: tx ' + txPackets + 'p ' + txKbps.toFixed(1) + 'kbit/s | ' +
        'rx ' + rxPackets + 'p ' + rxKbps.toFixed(1) + 'kbit/s | ' +
        'jbuf ' + queued + 'f/' + queued * audio.frameMs + 'ms' +
        ' | lost ' + rxLost + ' | shed ' + shed + ' | dropped ' + dropped +
        ' | underruns ' + underruns +
        (share === null ? '' : ' | discarded ' + (share * 100).toFixed(1) + '%') +
        (txStalled ? ' | tx-stalled ' + txStalled : ''));
  }, 5000);
}

// ---------------------------------------------------------- the accounts ----

// The accounts are kept in this browser, because they belong to the person
// sitting here rather than to the server: the server is handed them over the
// socket, holds them in memory for as long as it is keeping the registrations
// standing, and never writes them anywhere.
const CONFIG_KEY = 'websip-server.accounts';

function loadConfig() {
  try {
    return localStorage.getItem(CONFIG_KEY) || '';
  } catch (e) {
    return '';
  }
}

let configText = loadConfig();

function saveConfig(text) {
  configText = text;
  try {
    localStorage.setItem(CONFIG_KEY, text);
  } catch (e) {
    err('accounts: could not save them in this browser: ' + e.message);
  }
}

// sendAccounts hands them to the server, which is the only way it can register
// on our behalf. It goes over the same socket the call does.
function sendAccounts() {
  send({ type: 'accounts', config: configText });
}

// importFromAddress takes an account handed over in the address as
// #account=<line>, which is how a portal gives a telephone its line without
// anybody pasting one. The line goes in with the ones kept here, in place of a
// line for the same address, so a link sent again after a password change
// updates the account rather than adding a second one. The fragment is gone
// from the address bar before anything else happens: a fragment never reaches
// the server, and clearing it keeps the password out of the history too. It
// says whether the accounts changed.
function importFromAddress() {
  if (!location.hash) return false;
  const line = (new URLSearchParams(location.hash.slice(1)).get('account') || '').trim();
  history.replaceState(null, '', location.pathname + location.search);
  if (!line) return false;
  const address = addressOf(line);
  if (!address) {
    err('accounts: the link does not hold an account');
    return false;
  }
  const lines = configText.trim() ? configText.replace(/\s+$/, '').split('\n') : [];
  const i = lines.findIndex((l) => addressOf(l.trim().replace(/^#+\s*/, '')) === address);
  if (i >= 0) lines[i] = line;
  else lines.push(line);
  saveConfig(lines.join('\n'));
  log('accounts: ' + (i >= 0 ? 'updated ' : 'added ') + address + ' from the link');
  return true;
}

// addressOf is who an account line is, sip:user@host, without the password or
// anything after it. It is what tells a new line for an account apart from a
// new account.
function addressOf(line) {
  const m = /<(sip:[^>]*)>/i.exec(line) || /^(sip:[^;\s]*)/i.exec(line);
  if (!m) return '';
  const uri = m[1];
  const at = uri.lastIndexOf('@');
  if (at < 0) return '';
  const user = uri.slice(4, at).split(':')[0];
  return 'sip:' + user + '@' + uri.slice(at + 1).split(';')[0].toLowerCase();
}

// ------------------------------------------------------------- the sip log --

// Every SIP message every account sent and received goes into the same log as
// everything else, in the order it happened, tagged with the account it
// belongs to. One log rather than one each, and one log rather than a pane of
// its own: what a person reads this for is nearly always a question about
// order, and an order only exists if it is all in one place.
function addSipLines(lines) {
  for (const line of lines) {
    const arrow = line.dir === 'tx' ? '\u2192' : line.dir === 'rx' ? '\u2190' : '\u2022';
    if (!line.dir) {
      log('sip ' + arrow + ' ' + line.account + ': ' + line.text);
      continue;
    }
    log('sip ' + arrow + ' ' + line.account, line.dir, line.text);
  }
}

// switchAccount takes this phone on or off an account without deleting it.
//
// The configuration is the one place that says what this telephone has on it,
// so the switch edits the configuration: a line with a # in front of it is an
// account switched off, which is how it is said in baresip's own accounts
// file. Any other phone on the same account is unaffected, and the server only
// gives the registration up once nobody is left on it.
function switchAccount(account, on) {
  const lines = configText.split('\n');
  const i = account.line - 1;
  if (i < 0 || i >= lines.length) return;
  const bare = lines[i].trim().replace(/^#+\s*/, '');
  lines[i] = on ? bare : '# ' + bare;
  saveConfig(lines.join('\n'));
  log('accounts: ' + (on ? 'using ' : 'no longer using ') + (account.name || 'a line') +
      ' on this phone');
  if (!connected) {
    err('accounts: not connected, the change will go over on the next connection');
    return;
  }
  sendAccounts();
}

// ------------------------------------------------------------ the screens ---

function openGate() {
  renderAccounts();
  $('gate').hidden = false;
}

function closeGate() {
  $('gate').hidden = true;
  enterFullscreen(); // first, while the tap still counts as one
  ensureRingCtx().then((ready) => {
    if (ready) {
      ok('ringer: armed, this phone can ring now');
      primeRinger();
    } else {
      log('ringer: still blocked, set this site\'s autoplay permission to allow audio');
    }
  });
}

// openEditor shows the accounts as they were typed. An account passed in puts
// the caret on its line.
function openEditor(account) {
  const box = $('config');
  box.value = configText;
  $('editor').hidden = false;
  if (!account) return;
  // Put the caret on the line that was tapped, so editing it is one gesture
  // rather than a hunt through a textarea.
  const lines = configText.split('\n');
  let at = 0;
  for (let i = 0; i < lines.length && i < account.line - 1; i++) at += lines[i].length + 1;
  const end = at + (lines[account.line - 1] || '').length;
  try {
    box.focus({ preventScroll: true });
    box.setSelectionRange(at, end);
  } catch (e) {
    // A browser that will not place the caret still shows the text.
  }
}

function closeEditor() {
  $('editor').hidden = true;
}

function applyConfig() {
  const text = $('config').value;
  const lines = text.split('\n').filter((l) => l.trim() && !l.trim().startsWith('#'));
  if (lines.length > maxAccounts) {
    err('accounts: this server takes ' + maxAccounts + ', and there are ' + lines.length);
  }
  saveConfig(text);
  reported.clear();
  closeEditor();
  if (!connected) {
    err('accounts: not connected, they will go over on the next connection');
    return;
  }
  sendAccounts();
  log('accounts: saved ' + lines.length + (lines.length === 1 ? ' account' : ' accounts'));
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
    b.disabled = true;
    pad.append(b);
  }
}

// pressKey is a digit going somewhere: into the number being dialled, or down
// the line as a tone if there is already a call to send it on.
function pressKey(digit) {
  // A disabled button still reports a pointer going down on it, so a dead pad
  // has to say no here rather than leave it to the browser.
  if (!dialable()) return;
  if (call.state !== 'idle') {
    send({ type: 'digits', digits: digit });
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
  const box = $('number');
  if (box.value !== dialNumber) box.value = dialNumber;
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

  $('lines-chip').onclick = openGate;
  $('line-error').onclick = () => openEditor(accounts.find((a) => stateOf(a) === 'bad'));
  // The warning is the only place a notification problem is reported, so it is
  // also where the test belongs: the answer comes back into the log below it.
  $('push-warn').onclick = testPush;

  $('gate-ok').onclick = closeGate;
  $('gate-x').onclick = closeGate;
  // With no accounts there is no row to tap, so the empty state is the way in.
  $('account-empty').onclick = () => openEditor(null);

  $('editor-x').onclick = closeEditor;
  $('config-cancel').onclick = closeEditor;
  $('config-save').onclick = applyConfig;

  $('account-pick').onchange = () => { dialFrom = $('account-pick').value; };

  const box = $('number');
  box.oninput = () => {
    // Only what a telephone can dial gets in, however it was pasted.
    setDial(box.value.replace(/[^0-9*#+]/g, ''));
  };
  box.onkeydown = (e) => {
    if (e.key !== 'Enter') return;
    e.preventDefault();
    onCallKey();
  };
  $('back').onclick = () => setDial(dialNumber.slice(0, -1));

  // A wake lock is dropped whenever the page is hidden, so take it again.
  document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible' && call.state === 'up') keepScreenAwake();
  });

  window.addEventListener('pointerdown', primeRinger);
  window.addEventListener('keydown', primeRinger);
  window.addEventListener('pointerdown', askPush);
  window.addEventListener('keydown', askPush);

  window.addEventListener('keydown', (e) => {
    const tag = e.target.tagName;
    // Typing into the accounts is typing, not dialling.
    if (tag === 'INPUT' || tag === 'SELECT' || tag === 'TEXTAREA') return;
    // Leave the browser's own shortcuts alone.
    if (e.metaKey || e.ctrlKey || e.altKey) return;

    if (e.key === 'Escape') {
      if (!$('editor').hidden) closeEditor();
      else if (!$('gate').hidden) closeGate();
      return;
    }
    if (!$('editor').hidden || !$('gate').hidden) return;
    if (e.key === 'm' || e.key === 'M') { toggleMute(); return; }

    // The number keys dial. A telephone with a keyboard in front of it should
    // let you use the keyboard, and the pad it is typing into is on the page
    // whether or not anything has focus. Note that a button keeps focus after
    // it is clicked: refusing keys while one has it would mean the keyboard
    // stopped working the moment you touched a key with the mouse.
    if (/^[0-9*#+]$/.test(e.key)) {
      if (!dialable()) return;
      pressKey(e.key);
      e.preventDefault();
      return;
    }
    if (!dialable() || call.state !== 'idle') return;
    if (e.key === 'Backspace') {
      setDial(dialNumber.slice(0, -1));
      e.preventDefault();
      return;
    }
    // Enter on a focused button is that button being pressed, and the browser
    // is about to do it.
    if (e.key === 'Enter' && tag !== 'BUTTON') onCallKey();
  });

  window.addEventListener('beforeunload', () => {
    if (sock) sock.close(1000, 'page closed');
  });
}

async function boot() {
  // First, so the accounts are complete before anything reads them and the
  // address bar is empty before anybody can see it. A link followed while the
  // page is open changes only the fragment, which loads nothing, so that is
  // listened for as well.
  importFromAddress();
  addEventListener('hashchange', () => {
    if (!importFromAddress()) return;
    renderAccounts();
    if (connected) sendAccounts();
  });
  // Said here rather than left to the markup, so the one place that decides
  // whether there is a log is the one place that knows.
  logEl.hidden = !DEBUG;
  wireControls();
  buildPad();
  startTimer();
  startStats();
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

  log('telephone: sip accounts, one call, no codecs on the server');
  log('debug: this log is on because the url says debug=1');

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
    err('panic: this browser is missing what a call needs');
    if (!window.isSecureContext) {
      err('hint: a microphone needs https, or localhost');
    }
    if (typeof AudioEncoder === 'undefined' || typeof AudioDecoder === 'undefined') {
      err('hint: WebCodecs is missing, which is what encodes and decodes the opus');
      err('hint: Chrome and Edge have it everywhere; Firefox has it on the desktop');
      err('hint: from 130, and Firefox on Android has trailed the desktop here');
    }
    log('agent: ' + navigator.userAgent);
    bootError = 'this browser cannot make calls';
    render();
    return;
  }
  booted = true;

  // Notifications settle themselves alongside everything else: nothing about
  // making a call waits on them, and a browser that has none still works.
  initPush().catch((e) => err('push: ' + e.message));

  // The opening screen: what every account is doing, and the one click a
  // browser insists on before a page may make a sound.
  openGate();
  // Not awaited. Arming the ringer can wait for a gesture that has not
  // happened yet, and the accounts have nothing to do with the ringer: a
  // telephone whose lines only appear once you touch the screen is a
  // telephone that looks broken.
  armRinger().catch(() => { /* the ringer reports itself in the log */ });

  try {
    await connect();
  } catch (e) {
    err('panic: could not reach the server: ' + e.message);
    scheduleReconnect();
  }
  render();
}

boot().catch((e) => {
  err('panic: ' + (e && e.message ? e.message : e));
  bootError = 'startup failed';
  booted = false;
  render();
});
