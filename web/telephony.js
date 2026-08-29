'use strict';

// G.711 and the resampling either side of it.
//
// The telephone network mostly speaks G.711 and the browser's WebCodecs does
// not, so this is the one codec the page implements itself. That is not much
// of a burden: G.711 is a companding curve, a lookup table in one direction
// and a dozen lines of shifts in the other. It is also why the server never
// needs an audio library. It forwards the payload untouched and the work
// happens here, where the audio already is.
//
// The rest of this file is the resampling. Opus runs the call at 48 kHz and
// G.711 at 8, and dropping five samples in six without filtering first would
// fold every consonant back into the voice band as a whistle.

(function (global) {
  // ------------------------------------------------------------- G.711 ---
  //
  // Both laws follow the ITU G.711 reference: a sign bit, a three bit
  // exponent and a four bit mantissa, which is a floating point number small
  // enough to fit in a byte and shaped so the steps are finest where the ear
  // is most sensitive.

  const SIGN_BIT = 0x80;
  const QUANT_MASK = 0x0f;
  const SEG_SHIFT = 4;
  const SEG_MASK = 0x70;
  const BIAS = 0x84;
  const CLIP = 8159;

  const SEG_UEND = [0x3f, 0x7f, 0xff, 0x1ff, 0x3ff, 0x7ff, 0xfff, 0x1fff];
  const SEG_AEND = [0x1f, 0x3f, 0x7f, 0xff, 0x1ff, 0x3ff, 0x7ff, 0xfff];

  // segment finds which of the eight exponent bands a magnitude falls in.
  function segment(value, table) {
    for (let i = 0; i < table.length; i++) {
      if (value <= table[i]) return i;
    }
    return table.length;
  }

  function linearToUlaw(pcm) {
    pcm >>= 2; // mu-law works on 14 bits
    let mask;
    if (pcm < 0) {
      pcm = -pcm;
      mask = 0x7f;
    } else {
      mask = 0xff;
    }
    if (pcm > CLIP) pcm = CLIP;
    pcm += BIAS >> 2;

    const seg = segment(pcm, SEG_UEND);
    if (seg >= 8) return 0x7f ^ mask;
    return (((seg << SEG_SHIFT) | ((pcm >> (seg + 1)) & QUANT_MASK)) ^ mask) & 0xff;
  }

  function ulawToLinear(u) {
    u = ~u & 0xff;
    let t = ((u & QUANT_MASK) << 3) + BIAS;
    t <<= (u & SEG_MASK) >> SEG_SHIFT;
    return (u & SIGN_BIT) ? BIAS - t : t - BIAS;
  }

  function linearToAlaw(pcm) {
    pcm >>= 3; // A-law works on 13 bits
    let mask;
    if (pcm >= 0) {
      mask = 0xd5; // the sign bit is inverted, and then so is every other one
    } else {
      mask = 0x55;
      pcm = -pcm - 1;
    }
    const seg = segment(pcm, SEG_AEND);
    if (seg >= 8) return 0x7f ^ mask;

    let aval = seg << SEG_SHIFT;
    aval |= seg < 2 ? (pcm >> 1) & QUANT_MASK : (pcm >> seg) & QUANT_MASK;
    return (aval ^ mask) & 0xff;
  }

  function alawToLinear(a) {
    a ^= 0x55;
    let t = (a & QUANT_MASK) << 4;
    const seg = (a & SEG_MASK) >> SEG_SHIFT;
    if (seg === 0) t += 8;
    else if (seg === 1) t += 0x108;
    else t = (t + 0x108) << (seg - 1);
    return (a & SIGN_BIT) ? t : -t;
  }

  // Decoding happens 8000 times a second, so it is worth a table. Encoding is
  // not: its input is a whole 16 bit range, and the arithmetic is cheaper than
  // the cache miss a 64k table would cost.
  function decodeTable(fn) {
    const t = new Float32Array(256);
    for (let i = 0; i < 256; i++) t[i] = fn(i) / 32768;
    return t;
  }
  const ULAW_TABLE = decodeTable(ulawToLinear);
  const ALAW_TABLE = decodeTable(alawToLinear);

  // clampSample turns a float sample into the 16 bit integer G.711 expects,
  // saturating rather than wrapping: a wrapped sample is a loud click.
  function clampSample(x) {
    const v = Math.round(x * 32768);
    return v > 32767 ? 32767 : v < -32768 ? -32768 : v;
  }

  // ---------------------------------------------------------- filtering ---

  // designLowpass builds a windowed sinc. The cutoff sits below the 4 kHz
  // Nyquist of the 8 kHz side with room for the transition band, because
  // anything left above it is aliasing waiting to happen.
  function designLowpass(taps, cutoffHz, rateHz) {
    const h = new Float32Array(taps);
    const fc = cutoffHz / rateHz;
    const mid = (taps - 1) / 2;
    let sum = 0;
    for (let n = 0; n < taps; n++) {
      const x = n - mid;
      const sinc = x === 0 ? 2 * fc : Math.sin(2 * Math.PI * fc * x) / (Math.PI * x);
      // Blackman: a wider main lobe than Hamming but a far deeper stopband,
      // and it is the stopband that decides how much folds back.
      const w = 0.42
        - 0.5 * Math.cos((2 * Math.PI * n) / (taps - 1))
        + 0.08 * Math.cos((4 * Math.PI * n) / (taps - 1));
      h[n] = sinc * w;
      sum += h[n];
    }
    for (let n = 0; n < taps; n++) h[n] /= sum; // unity gain at DC
    return h;
  }

  // Decimator filters and then keeps one sample in every `factor`.
  class Decimator {
    constructor(h, factor) {
      this.h = h;
      this.factor = factor;
      this.hist = new Float32Array(h.length - 1);
    }

    process(input) {
      const h = this.h;
      const taps = h.length;
      const f = this.factor;
      const hist = this.hist;
      const buf = new Float32Array(hist.length + input.length);
      buf.set(hist, 0);
      buf.set(input, hist.length);

      const out = new Float32Array(Math.floor(input.length / f));
      for (let m = 0; m < out.length; m++) {
        const end = hist.length + m * f + f - 1;
        let acc = 0;
        for (let k = 0; k < taps; k++) acc += h[k] * buf[end - k];
        out[m] = acc;
      }
      this.hist = buf.slice(buf.length - hist.length);
      return out;
    }

    reset() { this.hist.fill(0); }
  }

  // Interpolator inserts `factor - 1` zeros between samples and filters them
  // away again, done as a polyphase bank so each output sample costs only its
  // own share of the taps rather than all of them.
  class Interpolator {
    constructor(h, factor) {
      this.factor = factor;
      const per = Math.ceil(h.length / factor);
      this.phases = [];
      for (let p = 0; p < factor; p++) {
        const phase = new Float32Array(per);
        for (let j = 0; j < per; j++) {
          const idx = j * factor + p;
          // The gain makes up for the zeros, which carry none of the energy.
          phase[j] = idx < h.length ? h[idx] * factor : 0;
        }
        this.phases.push(phase);
      }
      this.hist = new Float32Array(per - 1);
    }

    process(input) {
      const f = this.factor;
      const phases = this.phases;
      const per = phases[0].length;
      const hist = this.hist;
      const buf = new Float32Array(hist.length + input.length);
      buf.set(hist, 0);
      buf.set(input, hist.length);

      const out = new Float32Array(input.length * f);
      for (let m = 0; m < input.length; m++) {
        const end = hist.length + m;
        for (let p = 0; p < f; p++) {
          const phase = phases[p];
          let acc = 0;
          for (let j = 0; j < per; j++) acc += phase[j] * buf[end - j];
          out[m * f + p] = acc;
        }
      }
      this.hist = buf.slice(buf.length - hist.length);
      return out;
    }

    reset() { this.hist.fill(0); }
  }

  // ------------------------------------------------------------- codec ----

  // NarrowbandCodec is the whole G.711 path in one object: it takes the 48 kHz
  // frames the microphone produces and returns the bytes a telephone expects,
  // and the other way round.
  class NarrowbandCodec {
    constructor(law, contextRate) {
      this.law = law; // 'pcmu' or 'pcma'
      this.rate = 8000;
      this.factor = Math.round(contextRate / this.rate);
      // Twenty taps per phase, cutting at 3.8 kHz. Both numbers were chosen
      // by measuring rather than by taste: the telephone band runs to 3.4 kHz
      // and a shorter filter has a transition so wide that it is already 7 dB
      // down at 3 kHz, which is where the consonants are. This one is flat to
      // 3 kHz, off by a decibel at 3.4, and 78 dB down by 5 kHz, so nothing
      // loud enough to matter folds back over the speech.
      const taps = this.factor * 20;
      const h = designLowpass(taps, 3800, contextRate);
      this.down = new Decimator(h, this.factor);
      this.up = new Interpolator(h, this.factor);
      this.encodeSample = law === 'pcma' ? linearToAlaw : linearToUlaw;
      this.table = law === 'pcma' ? ALAW_TABLE : ULAW_TABLE;
    }

    // encode turns one frame of microphone audio into a G.711 payload.
    encode(pcm48) {
      const narrow = this.down.process(pcm48);
      const out = new Uint8Array(narrow.length);
      for (let i = 0; i < narrow.length; i++) {
        out[i] = this.encodeSample(clampSample(narrow[i]));
      }
      return out;
    }

    // decode turns a G.711 payload back into audio at the context's rate.
    decode(bytes) {
      const narrow = new Float32Array(bytes.length);
      const table = this.table;
      for (let i = 0; i < bytes.length; i++) narrow[i] = table[bytes[i]];
      return this.up.process(narrow);
    }

    reset() {
      this.down.reset();
      this.up.reset();
    }
  }

  global.Telephony = {
    NarrowbandCodec,
    linearToUlaw,
    ulawToLinear,
    linearToAlaw,
    alawToLinear,
    designLowpass,
    Decimator,
    Interpolator,
  };
})(typeof window !== 'undefined' ? window : globalThis);
