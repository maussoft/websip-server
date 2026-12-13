// Tests for web/worklets/playback-processor.js, the jitter buffer. Run with:
//
//     node playback_test.js
//
// Plain node and no framework, the same as the rest.
//
// What is being measured is steps. The buffer drops audio on purpose: it sheds
// a frame when it is holding more delay than it needs, it falls to silence
// when it runs dry, and it is handed frames that do not continue the last one
// when a packet is lost on the way. Each of those joins two pieces of audio
// that were never next to each other, and the step where they meet is what a
// click is. So every check below sends a tone through and asks how far the
// output ever moves from one sample to the next. A tone that was never cut
// moves by a known amount, and nothing the buffer does to it may move it
// further than that.

const fs = require('fs');
const vm = require('vm');
const path = require('path');

const RATE = 48000;
const FRAME = 960;      // 20 ms, one packet
const QUANTUM = 128;    // what the audio graph asks for at a time
const HZ = 317;         // not a whole number of cycles per frame, so a
const AMP = 0.5;        // dropped frame is a real jump rather than a no-op
const RAMP = Math.round((RATE * 2) / 1000); // the 2 ms the buffer fades over

// The furthest a clean tone travels between two samples. This is the yardstick:
// a seam that stays inside it is not a seam the ear can find.
const STRIDE = AMP * 2 * Math.PI * HZ / RATE;

let failures = 0;
function check(name, ok, detail) {
  if (ok) {
    console.log('ok   ' + name + (detail ? '  (' + detail + ')' : ''));
    return;
  }
  failures++;
  console.log('FAIL ' + name + (detail ? '  ' + detail : ''));
}

// ---------------------------------------------------------------- harness ---

// The worklet expects to be evaluated in an AudioWorkletGlobalScope, which is
// three names: the base class, the registration call, and the sample rate.
function load() {
  const scope = { sampleRate: RATE, console };
  scope.AudioWorkletProcessor = class {
    constructor() {
      this.port = {
        onmessage: null,
        sent: [],
        postMessage(m) { this.sent.push(m); },
      };
    }
  };
  scope.registerProcessor = (name, cls) => { scope.registered = cls; };
  vm.createContext(scope);
  vm.runInContext(
    fs.readFileSync(path.join(__dirname, 'web/worklets/playback-processor.js'), 'utf8'),
    scope);
  if (!scope.registered) throw new Error('the worklet registered no processor');
  return scope.registered;
}

const PlaybackProcessor = load();

function buffer(opts) {
  return new PlaybackProcessor({
    processorOptions: Object.assign(
      // statEvery is pushed out of the way so the only reports are the ones an
      // underrun sends, which is what the checks below look for.
      { targetFrames: 3, highFrames: 5, statEvery: 1e9 }, opts),
  });
}

// talker is the far end: one continuous tone handed over a frame at a time,
// with a way to say that some of it never arrived.
function talker() {
  let phase = 0;
  return {
    frame() {
      const f = new Float32Array(FRAME);
      for (let i = 0; i < FRAME; i++) {
        f[i] = AMP * Math.sin(phase);
        phase += 2 * Math.PI * HZ / RATE;
      }
      return f;
    },
    // lost advances the far end without producing anything, which is what a
    // packet that goes missing does to the audio either side of it.
    lost(frames = 1) { phase += 2 * Math.PI * HZ * FRAME * frames / RATE; },
  };
}

// post hands a frame over the way the page does. A copy goes in because the
// buffer ramps frames in place, and a test that compared against a reference
// the buffer had already edited would agree with anything.
function post(node, frame, gap) {
  node.port.onmessage({ data: { pcm: frame.slice(), gap: !!gap } });
}

function pull(node, quanta) {
  const out = new Float32Array(quanta * QUANTUM);
  for (let q = 0; q < quanta; q++) {
    const block = new Float32Array(QUANTUM);
    node.process([], [[block]]);
    out.set(block, q * QUANTUM);
  }
  return out;
}

// stride is the furthest the signal moves between two neighbouring samples.
function stride(a, from = 0) {
  let worst = 0;
  for (let i = from + 1; i < a.length; i++) {
    worst = Math.max(worst, Math.abs(a[i] - a[i - 1]));
  }
  return worst;
}

function rms(a) {
  let s = 0;
  for (let i = 0; i < a.length; i++) s += a[i] * a[i];
  return Math.sqrt(s / a.length);
}

const times = (n) => n.toFixed(2) + 'x the clean stride';

// ------------------------------------------------------------- the basics ---

// Nothing starts until there is a cushion to start with, because starting on
// the first frame to arrive means running dry on the first packet to be late.
{
  const node = buffer();
  const far = talker();
  post(node, far.frame());
  post(node, far.frame());
  const early = pull(node, 5);
  check('two frames is not enough to start on', rms(early) === 0, 'silent');
  post(node, far.frame());
  const started = pull(node, 5);
  check('the third frame is what starts it', rms(started) > 0.1, 'rms ' + rms(started).toFixed(3));
}

// A stream with nothing wrong with it must come out the way it went in. This
// is the check that stops the ramps from being applied everywhere: they are
// for seams, and an ordinary frame boundary is not one.
{
  const node = buffer();
  const far = talker();
  const sent = [];
  // Five frames is the most the buffer holds without deciding it is carrying
  // too much delay, so this is a stream nothing happens to.
  for (let i = 0; i < 5; i++) {
    const f = far.frame();
    sent.push(f);
    post(node, f);
  }
  const source = new Float32Array(5 * FRAME);
  sent.forEach((f, i) => source.set(f, i * FRAME));

  const out = pull(node, 35); // 4480 samples, comfortably inside what was sent
  let worst = 0;
  // Past the rise the buffer opens with, every sample must be the one that
  // was handed over.
  for (let i = RAMP; i < out.length; i++) {
    worst = Math.max(worst, Math.abs(out[i] - source[i]));
  }
  check('an undisturbed stream is passed through untouched', worst < 1e-6,
        'worst sample differs by ' + worst.toExponential(1));
  check('and it holds together across frame boundaries', stride(out, RAMP) <= STRIDE,
        times(stride(out, RAMP) / STRIDE));
}

// ---------------------------------------------------------- shedding delay ---

// The buffer has to be able to give delay back, or a call ratchets: every
// stall that refills it adds another cushion that never comes off again.
{
  const node = buffer();
  const far = talker();
  for (let i = 0; i < 8; i++) post(node, far.frame());
  check('a queue over the high water mark is deep enough to shed', node.queue.length === 8,
        node.queue.length + ' frames');
  const out = pull(node, 50);
  check('so a frame is dropped and 20ms of delay comes back', node.shed === 1,
        node.shed + ' shed');
  // The frame dropped is the quietest queued, which puts the seam in a pause
  // where there is one. During steady talking there is no pause to find, and
  // this is that case: every frame is as loud as every other.
  check('and the seam it leaves is inside the waveform', stride(out) <= STRIDE * 1.5,
        times(stride(out) / STRIDE));
  // A ramp that hid the step by fading the audio out would pass the check
  // above and ruin the call, so the level has to be accounted for too.
  const clean = AMP / Math.SQRT2;
  check('without the ramps eating the audio', rms(out) > clean * 0.95,
        'rms ' + rms(out).toFixed(4) + ' against a clean ' + clean.toFixed(4));
}

// ------------------------------------------------------------- running dry ---

{
  const node = buffer();
  const far = talker();
  for (let i = 0; i < 4; i++) post(node, far.frame());
  const out = pull(node, 40); // asks for more than the four frames hold

  check('a buffer asked for more than it holds runs dry', node.underruns === 1,
        node.underruns + ' underrun');
  check('and says so, because it is delay worth knowing about',
        node.port.sent.some(m => m && m.stat && !m.playing && m.underruns === 1), 'reported');
  check('the silence is arrived at rather than stepped into', stride(out) <= STRIDE * 1.5,
        times(stride(out) / STRIDE));
  const tail = out.subarray(out.length - QUANTUM);
  check('and it is silence once it gets there', rms(tail) === 0, 'rms 0');

  // Coming back up is the same edge in the other direction: the buffer refills
  // mid waveform and would otherwise step straight onto it.
  far.lost(6); // the far end kept talking while this end had nothing to play
  for (let i = 0; i < 3; i++) post(node, far.frame());
  const back = pull(node, 40);
  check('and it comes back up without a step', stride(back) <= STRIDE * 1.5,
        times(stride(back) / STRIDE));
  check('having actually started again', rms(back) > 0.1, 'rms ' + rms(back).toFixed(3));
}

// ------------------------------------------------------------ a lost packet ---

// The transport between two browsers is TCP and loses nothing, but the leg to
// a telephone is RTP and does, and either side may drop rather than bank audio
// it would deliver late. The page spots it as a gap in the sequence numbers
// and says so when it hands the frame over.
{
  const far = talker();
  const flagged = buffer();
  const ignored = buffer();
  const frames = [];
  for (let i = 0; i < 3; i++) frames.push(far.frame());
  far.lost();                       // one packet never arrives
  frames.push(far.frame());

  for (const node of [flagged, ignored]) {
    for (let i = 0; i < 3; i++) post(node, frames[i]);
  }
  post(flagged, frames[3], true);   // told about the gap
  post(ignored, frames[3], false);  // not told, which is the old behaviour

  const withFlag = pull(flagged, 28);
  const without = pull(ignored, 28);

  check('a frame that follows a lost packet joins without a step',
        stride(withFlag) <= STRIDE * 1.5, times(stride(withFlag) / STRIDE));
  // Without the flag there is nothing to tell this frame from any other, so
  // the step comes back. This is what says the flag is doing the work.
  check('and it is the gap being flagged that does it',
        stride(without) > STRIDE * 5, times(stride(without) / STRIDE));
}

// ------------------------------------------------- a seam with no tail left ---

// 960 samples is seven and a half render quanta, so every second frame
// boundary falls exactly on a quantum boundary with nothing of the outgoing
// frame left unplayed. A seam there has only a head to fade in, and the audio
// already out is stranded at whatever amplitude it reached. Which frame gets
// shed is decided by which is quietest, so this case cannot be steered from
// the outside; the join itself is asked instead.
{
  const node = buffer();
  node.current = null;      // nothing left unplayed
  node.last = -0.4432;      // and the output stopped mid waveform
  const far = talker();
  far.lost(3);
  const next = far.frame();
  const cold = next[0];
  node.join(null, next);
  check('a join with nothing left to fade rises from where the output is',
        Math.abs(next[0] - node.last) <= STRIDE,
        'step ' + Math.abs(next[0] - node.last).toFixed(4) +
        ' where it would have been ' + Math.abs(cold - node.last).toFixed(4));
}

// ------------------------------------------------------------ comfort noise ---

// A pause in what is sent is filled with a noise that is softer than the room was.
{
  const db = (a) => 20 * Math.log10(rms(a));
  const hum = (level) => Float32Array.from({ length: FRAME }, () => (Math.random() * 2 - 1) * Math.sqrt(3) * 10 ** (level / 20));
  // after is how loud a pause is that follows on these frames.
  const after = (node, frames) => {
    for (const f of frames) { post(node, f); pull(node, 7); }
    pull(node, 100);
    return db(pull(node, 400));
  };
  const far = talker();
  const speech = () => Array.from({ length: 10 }, () => far.frame());
  const quiet = (level) => Array.from({ length: 20 }, () => hum(level));

  const node = buffer({ comfort: true });
  check('the pause is softer than the room', Math.abs(after(node, [...speech(), ...quiet(-58)]) + 68) < 2, '-68 dB in a room of -58');
  check('not louder when somebody is cut off', Math.abs(after(node, Array.from({ length: 30 }, () => far.frame())) + 62) < 2, '-62 dB');
  check('and not silent when the room is', Math.abs(after(node, quiet(-100)) + 75) < 2, '-75 dB');

  for (let i = 0; i < 3; i++) post(node, new Float32Array(FRAME));
  pull(node, 4);
  check('it is gone when the voice is back', rms(pull(node, 10)) === 0, 'rms 0');

  const loud = buffer({ comfort: true });
  for (const f of speech()) { post(loud, f); pull(loud, 7); }
  const out = pull(loud, 400);
  check('nothing clicks where it comes in', stride(out) <= STRIDE * 1.5, times(stride(out) / STRIDE));

  loud.port.onmessage({ data: { comfort: false } });
  pull(loud, 10);
  check('an outside line has none', rms(pull(loud, 10)) === 0, 'rms 0');
}

// ------------------------------------------------------------------ restart ---

// The far end reloading, or a different one arriving, has nothing to do with
// what is queued.
{
  const node = buffer();
  const far = talker();
  for (let i = 0; i < 5; i++) post(node, far.frame());
  pull(node, 10);
  node.port.onmessage({ data: 'reset' });
  const out = pull(node, 10);
  check('a reset drops what was queued', node.queue.length === 0, 'queue empty');
  check('and leaves silence behind', rms(out) === 0, 'rms 0');
}

console.log(failures ? '\n' + failures + ' failure(s)' : '\nall checks passed');
process.exit(failures ? 1 : 0);
