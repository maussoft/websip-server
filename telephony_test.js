// Tests for web/telephony.js, the G.711 codec and the resampling either side
// of it. Run with:
//
//     node telephony_test.js
//
// Plain node and no framework, for the same reason the server has no
// dependencies: there is nothing here that needs one.

require('./web/telephony.js');
const T = globalThis.Telephony;

let failures = 0;
function check(name, ok, detail) {
  if (ok) {
    console.log('ok   ' + name + (detail ? '  (' + detail + ')' : ''));
    return;
  }
  failures++;
  console.log('FAIL ' + name + (detail ? '  ' + detail : ''));
}

// ---------------------------------------------------------------- G.711 ---
//
// Companding trades absolute accuracy for a constant relative accuracy, which
// is the point of it: the error has to stay proportional to the signal across
// the whole range rather than being small at the top and swamping the bottom.

for (const [law, enc, dec] of [
  ['mu-law', T.linearToUlaw, T.ulawToLinear],
  ['A-law', T.linearToAlaw, T.alawToLinear],
]) {
  let worstRelative = 0;
  let outOfRange = 0;
  const codes = new Set();
  for (let v = -32768; v < 32768; v++) {
    const byte = enc(v);
    if (!Number.isInteger(byte) || byte < 0 || byte > 255) outOfRange++;
    codes.add(byte);
    if (Math.abs(v) > 1000) {
      worstRelative = Math.max(worstRelative, Math.abs(dec(byte) - v) / Math.abs(v));
    }
  }
  check(law + ' encodes to a byte', outOfRange === 0, outOfRange + ' out of range');
  check(law + ' uses the whole code space', codes.size >= 255, codes.size + ' codes');
  // Eight bit companding gives a little over 3%. Much more than that means the
  // exponent or the mantissa is being assembled wrongly.
  check(law + ' round trip stays proportional', worstRelative < 0.05,
        'worst ' + (worstRelative * 100).toFixed(2) + '%');
}

// A-law and mu-law must not be interchangeable, which is the bug you get from
// sharing a table between them by accident.
let sameCount = 0;
for (let v = -32768; v < 32768; v += 7) {
  if (T.linearToUlaw(v) === T.linearToAlaw(v)) sameCount++;
}
check('the two laws are actually different', sameCount < 1000, sameCount + ' bytes agree');

// ------------------------------------------------------------ resampling ---

function tone(hz, n, rate, from) {
  const a = new Float32Array(n);
  for (let i = 0; i < n; i++) a[i] = 0.5 * Math.sin((2 * Math.PI * hz * (i + from)) / rate);
  return a;
}
function rms(a) {
  let s = 0;
  for (let i = 0; i < a.length; i++) s += a[i] * a[i];
  return Math.sqrt(s / a.length);
}

// gainAt sends a tone through the whole path and reports what comes back,
// skipping the frames it takes for the filters to fill.
function gainAt(hz) {
  const codec = new T.NarrowbandCodec('pcma', 48000);
  let out = 0;
  let inp = 0;
  for (let f = 0; f < 12; f++) {
    const frame = tone(hz, 960, 48000, f * 960);
    const bytes = codec.encode(frame);
    if (bytes.length !== 160) throw new Error('20ms of 8kHz is 160 bytes, got ' + bytes.length);
    const back = codec.decode(bytes);
    if (back.length !== 960) throw new Error('20ms of 48kHz is 960 samples, got ' + back.length);
    if (f >= 8) {
      out += rms(back);
      inp += rms(frame);
    }
  }
  return out / inp;
}

const dB = (g) => (20 * Math.log10(Math.max(g, 1e-12))).toFixed(1) + ' dB';

// The telephone band. All of it has to survive, not just the vowels: 3 kHz is
// where the difference between "s" and "f" lives.
for (const hz of [300, 1000, 2000, 3000]) {
  const g = gainAt(hz);
  check(hz + ' Hz passes through the telephone band', g > 0.85 && g < 1.15, dB(g));
}

// Above the 4 kHz Nyquist of the narrowband side, anything that survives folds
// back down on top of the speech, so it has to be gone rather than merely
// quiet.
for (const [hz, floor] of [[6000, 0.01], [8000, 0.01], [12000, 0.01]]) {
  const g = gainAt(hz);
  check(hz + ' Hz is rejected before it can alias', g < floor, dB(g));
}

// A frame boundary must not be audible: the filters carry their history, so
// splitting one tone across many frames has to give the same answer as not.
const codec = new T.NarrowbandCodec('pcmu', 48000);
codec.encode(tone(1000, 960, 48000, 0));
const seam = codec.decode(codec.encode(tone(1000, 960, 48000, 960)));
let jump = 0;
for (let i = 1; i < seam.length; i++) jump = Math.max(jump, Math.abs(seam[i] - seam[i - 1]));
// One sample of a 1 kHz sine at 48 kHz moves by about 0.065 of its amplitude.
check('frames join without a step', jump < 0.15, 'largest step ' + jump.toFixed(3));

// reset clears the history, which is what happens when the far end restarts.
codec.reset();
const afterReset = codec.decode(codec.encode(new Float32Array(960)));
check('reset leaves silence behind', rms(afterReset) < 1e-6, 'rms ' + rms(afterReset).toExponential(1));

console.log(failures ? '\n' + failures + ' failure(s)' : '\nall checks passed');
process.exit(failures ? 1 : 0);
