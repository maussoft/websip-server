// The audio of one call: microphone to Opus to the socket, and back. The
// jitter buffer and the framing are worklets.

import './telephony.js'; // G.711, which the telephone network speaks and no browser

const TYPES = { opus: 1, pcmu: 2, pcma: 3 };
const ASK = 4; // a frame the other side sends straight back, as a REPLY
const REPLY = 5;
const VOICE = 6; // Opus in a group call, with the slot of whoever it is
const ASK_EVERY = 2000;
const RATE = 48000;
const HOLD = 500; // milliseconds that are still sent after the last sound
const BEFORE = 3; // frames sent from before a sound, as many as the jitter buffer waits for

// opusHead is the header some decoders want when packets come without a
// container around them.
function opusHead() {
  const b = new Uint8Array(19);
  b.set([0x4f, 0x70, 0x75, 0x73, 0x48, 0x65, 0x61, 0x64]); // "OpusHead"
  b[8] = 1; // version
  b[9] = 1; // channels
  const v = new DataView(b.buffer);
  v.setUint16(10, 312, true); // pre-skip
  v.setUint32(12, RATE, true);
  return b;
}

// firstSupported finds the first configuration a browser takes, so that a
// setting it does not know costs the setting and not the call.
async function firstSupported(api, candidates) {
  for (const cfg of candidates) {
    try {
      if ((await api.isConfigSupported(cfg)).supported) return cfg;
    } catch (e) { /* it does not know one of the values */ }
  }
  throw new Error('This browser cannot encode the audio of a call.');
}

export function canCall() {
  return window.isSecureContext && !!(navigator.mediaDevices && navigator.mediaDevices.getUserMedia) &&
    typeof AudioWorkletNode !== 'undefined' && typeof AudioEncoder !== 'undefined' &&
    typeof AudioDecoder !== 'undefined';
}

// decibels is how loud a frame is.
function decibels(pcm) {
  let sum = 0;
  for (const v of pcm) sum += v * v;
  return 10 * Math.log10(sum / pcm.length + 1e-10);
}

// Voice tells speech from a quiet microphone. What counts as quiet follows the
// noise in the room: a fixed level would let a fan through, or cut off somebody
// who speaks softly. When in doubt it is speech.
export class Voice {
  constructor(frameMs) {
    this.frameMs = frameMs;
    this.floor = -60; // how loud the room is by itself, in decibels
    this.left = 0; // milliseconds still to be sent
  }

  // speaking takes how loud the next frame is and reports whether to send it.
  // The floor goes down fast and up slowly, as even somebody who goes on
  // talking is quiet between words. It stops well below speech, so that a very
  // noisy room is sent all the time rather than a voice not at all.
  speaking(db) {
    if (db > this.floor + 10) this.left = HOLD;
    else this.left = Math.max(0, this.left - this.frameMs);
    const step = db < this.floor ? (db - this.floor) * 0.3 : Math.min(db - this.floor, this.frameMs / 500);
    this.floor = Math.min(-45, Math.max(-65, this.floor + step));
    return this.left > 0;
  }
}

// Far is somebody we hear: the way from their frames to the speaker. In a call
// between two there is one, and in a group one for each of the others.
class Far {
  constructor(audio) {
    this.audio = audio;
    this.decoder = this.playback = null;
    this.voice = null;
    this.at = 0; // when they were last heard
    this.buffered = 0; // frames that are waiting to be played
    this.restarted();
  }

  // restarted is them beginning their numbering again.
  restarted() {
    this.lastSeq = null;
    this.rxAt = 0;
    this.gaps = new Set();
  }

  open() {
    const { audio } = this;
    this.decoder = new AudioDecoder({ output: (data) => this.decoded(data), error: (e) => console.error('audio:', e.message) });
    this.decoder.configure(audio.decoding);
    this.playback = new AudioWorkletNode(audio.ctx, 'playback-processor', {
      numberOfInputs: 0, outputChannelCount: [1],
      processorOptions: { targetFrames: 3, highFrames: 5, maxFrames: 25 },
    });
    this.playback.port.onmessage = (e) => { if (e.data.stat && e.data.playing) this.buffered = e.data.queued; };
    this.playback.connect(audio.ctx.destination);
  }

  comfort(on) { if (this.playback) this.playback.port.postMessage({ comfort: on }); }

  close() {
    if (this.decoder && this.decoder.state !== 'closed') this.decoder.close();
    if (this.playback) this.playback.disconnect();
    this.playback = null;
  }

  // take is one frame of theirs.
  take(codec, seq, payload) {
    const { audio } = this;
    if (codec === 'opus' && (!this.decoder || this.decoder.state !== 'configured')) return;
    let gap = false;
    if (this.lastSeq !== null) {
      const step = (seq - this.lastSeq) >>> 0;
      if (step === 0) return;
      if (step > 0x7fffffff) {
        // Late, and then there is no place for it any more. Very late, and it
        // is the numbering that has begun again.
        if (((this.lastSeq - seq) >>> 0) < 1000) return;
      } else if (step > 1 && step <= 1000) {
        audio.lost += step - 1;
        gap = true;
      }
    }
    this.lastSeq = seq;
    audio.heard++;
    if (codec !== 'opus') {
      this.play(audio.law(codec, 'in').decode(payload), gap);
      return;
    }
    // The end of a gap is smoothed over in the jitter buffer, which the packet
    // reaches by way of the decoder. The timestamp is what ties them together.
    if (gap) {
      if (this.gaps.size > 50) this.gaps.clear();
      this.gaps.add(this.rxAt);
    }
    const duration = audio.settings.frameMs * 1000;
    this.decoder.decode(new EncodedAudioChunk({ type: 'key', timestamp: this.rxAt, duration, data: payload }));
    this.rxAt += duration;
  }

  decoded(data) {
    const options = { planeIndex: 0, format: 'f32-planar' };
    const pcm = new Float32Array(data.allocationSize(options) / 4);
    data.copyTo(pcm, options);
    const gap = this.gaps.delete(data.timestamp);
    data.close();
    this.play(pcm, gap);
  }

  play(pcm, gap) {
    if (!this.playback) return;
    if (!this.voice) this.voice = new Voice(this.audio.settings.frameMs);
    this.voice.speaking(decibels(pcm));
    this.at = performance.now();
    this.playback.port.postMessage({ pcm, gap }, [pcm.buffer]);
  }

  // talking is judged by the sound, because an outside line also sends silence.
  talking() { return !!this.voice && this.voice.left > 0 && performance.now() - this.at < 250; }
}

export class CallAudio {
  // send takes a frame for the server, and the number of bytes that may be
  // waiting on the socket before it is better left out.
  constructor(send) {
    this.send = send;
    this.codec = 'opus'; // what the other side wants to be sent
    this.settings = { frameMs: 20, bitrate: 24000 };
    this.sink = '';
    this.clear();
  }

  clear() {
    this.up = false;
    this.muted = false;
    this.nodes = [];
    this.stream = this.ctx = this.encoder = this.decoding = null;
    this.txSeq = 0;
    this.micAt = 0;
    this.micHeardAt = 0; // one that was pulled out gives nothing any more
    this.codec = 'opus';
    this.pauses = false; // whether silence may be left out
    this.voice = null;
    this.held = []; // the last frames that were not sent, for when a sound follows
    this.narrow = {}; // a G.711 converter for each law and direction
    // In a group call nothing comes in on far, and its noise is that of the call.
    this.far = new Far(this);
    this.slots = null; // in a group call, who may be heard
    this.voices = new Map(); // and the voices of those who were
    this.restarted();
  }

  // restarted is the other side beginning its numbering again.
  restarted() {
    this.far.restarted();
    this.heard = 0;
    this.lost = 0;
    this.asked = new Map(); // when each question about the delay was sent
    this.trips = []; // how long the last few took to come back
  }

  // start opens the microphone and everything behind it. It belongs in the
  // click that dials or answers, because a browser allows it there. Starting
  // twice is one start.
  start() {
    if (!this.starting) {
      this.starting = this.open().catch((e) => {
        this.stop();
        if (e.name === 'NotAllowedError') throw new Error('A call needs the microphone, and it was refused.');
        if (e.name === 'NotFoundError') throw new Error('A call needs a microphone, and there is none.');
        throw e;
      });
    }
    return this.starting;
  }

  async open() {
    if (!canCall()) throw new Error('This browser cannot make calls.');
    const turn = this.turn = {}; // stop() may come while any of this is waiting
    const still = () => { if (this.turn !== turn) throw new Error('The call was over before it began.'); };
    // Before the microphone: on a phone this decides which speaker is used.
    this.session('play-and-record');
    // Also before it, because by the time somebody has allowed the microphone
    // the browser may have forgotten the click.
    const ctx = this.ctx = new AudioContext({ sampleRate: RATE, latencyHint: 'interactive' });
    ctx.resume().catch(() => {});
    const stream = await navigator.mediaDevices.getUserMedia({
      audio: { channelCount: 1, sampleRate: RATE, echoCancellation: true, noiseSuppression: true, autoGainControl: true },
    });
    if (this.turn !== turn) stream.getTracks().forEach((t) => t.stop());
    still();
    this.stream = stream;
    if (ctx.state !== 'running') {
      // Without a click behind it this may wait for one for ever. With one it is
      // the device that takes its time, and a headset can need seconds.
      const clicked = !navigator.userActivation || navigator.userActivation.hasBeenActive;
      await Promise.race([ctx.resume(), new Promise((r) => setTimeout(r, clicked ? 8000 : 500))]);
      still();
      if (ctx.state !== 'running') {
        throw new Error(clicked ? 'The sound did not start. Check the speaker or headset of this device.'
          : 'The browser wants a click before it plays sound.');
      }
    }
    await ctx.audioWorklet.addModule('/worklets/capture-processor.js');
    await ctx.audioWorklet.addModule('/worklets/playback-processor.js');
    still();
    await this.codecs(still);
    this.graph();
    if (this.sink) await this.setOutput(this.sink).catch(() => { this.sink = ''; });
    still();
    this.up = true;
    this.asking = setInterval(() => this.ask(), ASK_EVERY);
  }

  async codecs(still) {
    const frame = this.settings.frameMs * 1000;
    const base = { codec: 'opus', sampleRate: RATE, numberOfChannels: 1 };
    const out = { ...base, bitrate: this.settings.bitrate };
    const encoding = await firstSupported(AudioEncoder, [
      { ...out, opus: { frameDuration: frame, application: 'voip', useinbandfec: true, complexity: 9 } },
      { ...out, opus: { frameDuration: frame, useinbandfec: true } },
      { ...out, opus: { frameDuration: frame } },
      out,
    ]);
    this.decoding = await firstSupported(AudioDecoder, [{ ...base, description: opusHead() }, base]);
    still();
    const error = (e) => console.error('audio:', e.message);
    this.encoder = new AudioEncoder({ output: (chunk) => this.encoded(chunk), error });
    this.encoder.configure(encoding);
  }

  graph() {
    const ctx = this.ctx;
    const capture = new AudioWorkletNode(ctx, 'capture-processor', {
      outputChannelCount: [1], processorOptions: { frameSize: RATE * this.settings.frameMs / 1000 },
    });
    capture.port.onmessage = (e) => this.captured(e.data);
    const source = ctx.createMediaStreamSource(this.stream);
    // A node only runs on a path to the speakers, so the microphone gets one
    // that is silent.
    const silent = ctx.createGain();
    silent.gain.value = 0;
    source.connect(capture).connect(silent).connect(ctx.destination);

    this.far.open();
    this.far.comfort(this.pauses);
    this.nodes = [source, capture, silent];
  }

  stop() {
    this.turn = null;
    this.starting = null;
    clearInterval(this.asking);
    if (this.encoder && this.encoder.state !== 'closed') this.encoder.close();
    for (const far of [this.far, ...this.voices.values()]) far.close();
    for (const n of this.nodes) n.disconnect();
    if (this.stream) this.stream.getTracks().forEach((t) => t.stop());
    if (this.ctx) this.ctx.close();
    this.session('auto');
    this.clear();
  }

  // leaveOutSilence is whether both sides send nothing while nobody speaks. What
  // is left out here is filled with a soft noise there, and the other way around.
  leaveOutSilence(on) {
    this.pauses = on;
    this.far.comfort(on);
  }

  // group says whose voices there are in a group call, by their slots. Whoever is
  // not among them is not heard.
  group(slots) {
    this.slots = new Set(slots);
    for (const [slot, far] of this.voices) {
      if (this.slots.has(slot)) continue;
      far.close();
      this.voices.delete(slot);
    }
  }

  // session tells the system that this is a telephone call, which is the only
  // say a page has in whether a phone uses the earpiece.
  session(type) {
    try {
      if (navigator.audioSession) navigator.audioSession.type = type;
    } catch (e) { /* it has the object and not the type */ }
  }

  law(name, direction) {
    const key = name + direction;
    if (!this.narrow[key]) this.narrow[key] = new window.Telephony.NarrowbandCodec(name, RATE);
    return this.narrow[key];
  }

  captured(pcm) {
    const timestamp = this.micAt;
    this.micAt += this.settings.frameMs * 1000;
    this.micHeardAt = performance.now();
    if (!this.voice) this.voice = new Voice(this.settings.frameMs);
    const speaking = this.voice.speaking(decibels(pcm));
    if (!this.up || this.muted) {
      // What was said while muted is not to be heard afterwards.
      this.held = [];
      this.voice.left = 0;
      return;
    }
    if (this.pauses && !speaking) {
      this.held.push({ pcm, timestamp });
      if (this.held.length > BEFORE) this.held.shift();
      return;
    }
    // The first sound of a word is often too soft to be noticed.
    for (const frame of this.held.splice(0)) this.encode(frame.pcm, frame.timestamp);
    this.encode(pcm, timestamp);
  }

  encode(pcm, timestamp) {
    if (this.codec !== 'opus') {
      this.frame(this.codec, this.law(this.codec, 'out').encode(pcm));
      return;
    }
    if (this.encoder.state !== 'configured') return;
    const data = new AudioData({
      format: 'f32', sampleRate: RATE, numberOfFrames: pcm.length, numberOfChannels: 1, timestamp, data: pcm,
    });
    this.encoder.encode(data);
    data.close();
  }

  // talking is who is: we, the other side, and in a group call which slots.
  talking() {
    const now = performance.now();
    return {
      me: this.up && !this.muted && !!this.voice && this.voice.left > 0 && now - this.micHeardAt < 250,
      them: this.up && this.far.talking(),
      slots: new Set([...this.voices].filter(([, far]) => far.talking()).map(([slot]) => slot)),
    };
  }

  encoded(chunk) {
    const payload = new Uint8Array(chunk.byteLength);
    chunk.copyTo(payload);
    this.frame('opus', payload);
  }

  frame(codec, payload) {
    const buf = new ArrayBuffer(5 + payload.length);
    const view = new DataView(buf);
    view.setUint8(0, TYPES[codec]);
    view.setUint32(1, this.txSeq);
    new Uint8Array(buf, 5).set(payload);
    this.txSeq = (this.txSeq + 1) >>> 0;
    // A fifth of a second.
    const bitrate = codec === 'opus' ? this.settings.bitrate : 64000;
    this.send(buf, Math.max(512, bitrate / 8 / 5));
  }

  // ---- the delay ----

  // ask finds out how long the way there and back is. The question waits
  // wherever the audio waits. The telephone network has nobody to answer it, and in
  // a group there is no single other side.
  ask() {
    if (this.codec !== 'opus' || this.slots) return;
    this.askSeq = ((this.askSeq || 0) + 1) >>> 0;
    this.asked.set(this.askSeq, performance.now());
    if (this.asked.size > 10) this.asked.delete(this.asked.keys().next().value);
    this.measure(ASK, this.askSeq);
  }

  measure(type, seq) {
    const buf = new ArrayBuffer(5);
    const view = new DataView(buf);
    view.setUint8(0, type);
    view.setUint32(1, seq);
    this.send(buf, Infinity);
  }

  replied(seq) {
    const at = this.asked.get(seq);
    if (at === undefined) return;
    this.asked.delete(seq);
    this.trips.push(performance.now() - at);
    if (this.trips.length > 5) this.trips.shift();
  }

  // delay is about how many milliseconds ago the other side said what is heard
  // now, or null if that is not known: half the way there and back, a frame
  // that had to be full before it could be sent, what waits in the jitter
  // buffer, and the way to the speaker. The way from the microphone is left
  // out, as no browser tells.
  delay() {
    if (!this.up || !this.trips.length) return null;
    // The middle one, so that a single hiccup does not show.
    const trip = [...this.trips].sort((a, b) => a - b)[this.trips.length >> 1];
    const speaker = ((this.ctx.baseLatency || 0) + (this.ctx.outputLatency || 0)) * 1000;
    return Math.round(trip / 2 + (1 + this.far.buffered) * this.settings.frameMs + speaker);
  }

  receive(buf) {
    if (!this.up || buf.byteLength < 5) return;
    const view = new DataView(buf);
    const type = view.getUint8(0);
    if (type === ASK) this.measure(REPLY, view.getUint32(1));
    if (type === REPLY) this.replied(view.getUint32(1));
    if (type === ASK || type === REPLY || buf.byteLength === 5) return;
    if (type === VOICE) {
      this.hear(view.getUint8(1), buf);
      return;
    }
    const codec = Object.keys(TYPES).find((name) => TYPES[name] === type);
    if (codec && !this.slots) this.far.take(codec, view.getUint32(1), new Uint8Array(buf, 5));
  }

  // hear is audio in a group call.
  hear(slot, buf) {
    if (!this.slots || !this.slots.has(slot) || buf.byteLength < 7) return;
    let far = this.voices.get(slot);
    if (!far) {
      far = new Far(this);
      far.open();
      this.voices.set(slot, far);
    }
    far.take('opus', new DataView(buf).getUint32(2), new Uint8Array(buf, 6));
  }

  // poor reports whether much was lost since it was last asked.
  poor() {
    const all = this.heard + this.lost;
    const bad = all > 50 && this.lost / all > 0.05;
    this.heard = this.lost = 0;
    return bad;
  }

  // outputs are the speakers the browser lets a page choose between. A phone
  // keeps that to itself.
  async outputs() {
    if (!this.ctx || typeof this.ctx.setSinkId !== 'function') return [];
    const all = await navigator.mediaDevices.enumerateDevices();
    return all.filter((d) => d.kind === 'audiooutput');
  }

  async setOutput(id) {
    await this.ctx.setSinkId(id === 'default' ? '' : id);
    this.sink = id;
  }
}
