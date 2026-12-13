// Jitter buffer and playback. Decoded frames arrive from the main thread at
// whatever rate the network delivers them; the audio graph pulls at a strict
// rate. A few frames of slack absorbs the difference.
//
// The slack has to be able to shrink again, which is the part that is easy to
// get wrong. Two clocks are never exactly equal: if the far microphone runs a
// few parts per million fast, or a stall empties the buffer and it refills,
// the queue grows and every frame in it is delay the listener pays for. A
// buffer that only ever grows turns a call into a ratchet, so this one sheds
// frames once it is holding more than it needs.
//
// Shedding a frame, running dry, and a packet lost on the way all end the same
// way: two pieces of audio that were never next to each other get played back
// to back, and the step between them is heard as a click. Nothing here can put
// the missing audio back, but it can make sure the seam is left at zero and
// come back from zero, and a couple of milliseconds of ramp is the difference
// between a pop and a dip nobody notices.
//
// The other side sends nothing while nobody speaks there, and complete silence
// sounds like a call that was lost. So a pause is filled with a very soft noise,
// well below what the room was in the last quiet moment before it: enough to
// hear that the line is open, and not enough to notice.
const RECENT = 25;       // frames in which to look for that moment
const BELOW = 0.316;     // 10 dB softer than the room
const SOFTEST = 0.00018; // -75 dB, when the room gives nothing
const LOUDEST = 0.0008;  // -62 dB, when they were cut off in the middle of a word
const DULL = 0.95;       // takes the hiss out of the noise, as a room has little

class PlaybackProcessor extends AudioWorkletProcessor {
  constructor(options) {
    super();
    const opts = options.processorOptions || {};
    this.target = opts.targetFrames || 3;   // frames to hold before starting
    this.high = opts.highFrames || this.target + 2; // shed above this
    this.max = opts.maxFrames || 25;        // hard cap, a last resort
    this.statEvery = opts.statEvery || 375; // render quanta between reports
    this.shedEvery = opts.shedEvery || 75;  // quanta between sheds, about 200ms
    // Long enough to take the edge off a step, short enough that nothing of
    // the speech is audibly missing. Two milliseconds is a couple of cycles
    // of the lowest pitch a voice reaches.
    this.ramp = Math.max(1, Math.round((sampleRate * (opts.rampMs || 2)) / 1000));

    this.queue = [];
    this.current = null;
    this.offset = 0;
    this.primed = false;
    this.underruns = 0;
    this.shed = 0;
    this.dropped = 0;
    this.quanta = 0;
    this.cooldown = 0;
    this.last = 0;    // last sample emitted, where a concealed tail starts
    this.fadeIn = 0;  // samples of rise still owed after a silence

    this.comfort = !!opts.comfort;
    this.recent = [];     // how loud the last frames were
    this.room = 0.00032;  // how loud the noise is, -70 dB until something was heard
    this.noise = 0;       // its last sample
    this.noiseGain = 0;   // from 0 to 1, as it comes and goes

    this.port.onmessage = (e) => {
      const msg = e.data;
      if (msg === 'reset') {
        this.queue.length = 0;
        this.current = null;
        this.offset = 0;
        this.primed = false;
        this.last = 0;
        this.fadeIn = this.ramp;
        return;
      }
      if (msg.comfort !== undefined) {
        this.comfort = msg.comfort;
        return;
      }
      const frame = msg.pcm;
      this.recent.push(this.loudness(frame));
      if (this.recent.length > RECENT) this.recent.shift();
      // The packet before this one never arrived, so this frame does not
      // continue the last one: it starts wherever the far talker had got to.
      if (msg.gap) this.join(this.tail(), frame);
      this.queue.push(frame);
      if (this.queue.length > this.max) {
        // Far too late to be useful: drop the oldest rather than grow further.
        this.dropped += this.queue.length - this.max;
        this.queue.splice(0, this.queue.length - this.max);
        this.join(this.current, this.queue[0]);
      }
      if (!this.primed && this.queue.length >= this.target) {
        this.primed = true;
        this.fadeIn = this.ramp;
      }
    };
  }

  // loudness is the root mean square. Sampling every eighth value is plenty to
  // tell speech from silence.
  loudness(frame) {
    let energy = 0;
    for (let i = 0; i < frame.length; i += 8) energy += frame[i] * frame[i];
    return Math.sqrt(energy / Math.ceil(frame.length / 8));
  }

  // tail is the last audio that will be played before whatever arrives next.
  tail() {
    return this.queue.length ? this.queue[this.queue.length - 1] : this.current;
  }

  // join ramps the audio either side of a seam down to and up from zero. Only
  // samples that have not been played yet can be changed, so the frame the
  // graph is in the middle of is faded from the play position on rather than
  // over its whole tail.
  join(before, after) {
    if (before) {
      const floor = before === this.current ? this.offset : 0;
      const n = Math.min(this.ramp, before.length - floor);
      for (let i = 0; i < n; i++) {
        const k = before.length - n + i;
        before[k] *= 0.5 * (1 + Math.cos((Math.PI * (i + 1)) / n));
      }
    }
    if (after) {
      const n = Math.min(this.ramp, after.length);
      // Where the outgoing frame had already been played to its last sample
      // there is no tail left to fade, and the audio out is stranded at
      // whatever amplitude it reached: rise from there rather than from zero,
      // which would be the same step by another name. With a tail to fade,
      // `from` is zero and this is the plain rise it looks like.
      const from = before ? 0 : this.last;
      for (let i = 0; i < n; i++) {
        const g = 0.5 * (1 - Math.cos((Math.PI * (i + 1)) / n));
        after[i] = from * (1 - g) + after[i] * g;
      }
    }
  }

  // dropQuietest removes one frame to give back 20 ms of delay, choosing the
  // quietest one queued so the seam lands in a pause rather than mid syllable.
  dropQuietest() {
    let pick = 0;
    let quietest = Infinity;
    for (let i = 0; i < this.queue.length; i++) {
      const loud = this.loudness(this.queue[i]);
      if (loud < quietest) {
        quietest = loud;
        pick = i;
      }
    }
    // During steady talking the quietest frame is still loud, so where the
    // two neighbours meet needs the ramp as much as any other seam.
    const before = pick > 0 ? this.queue[pick - 1] : this.current;
    this.queue.splice(pick, 1);
    this.join(before, this.queue[pick]);
    this.shed++;
  }

  // conceal ends a quantum that ran out of audio. Stepping straight to silence
  // from whatever the waveform was doing is a click in its own right, on top
  // of the gap, so this decays from the last sample emitted instead.
  conceal(out, from) {
    const n = Math.max(0, Math.min(this.ramp, out.length - from));
    for (let i = 0; i < n; i++) {
      out[from + i] = this.last * 0.5 * (1 + Math.cos((Math.PI * (i + 1)) / n));
    }
    out.fill(0, from + n);
    this.last = 0;
  }

  // rise brings the output back up after a silence, over as many quanta as the
  // ramp needs. A refilled buffer starts mid waveform and would otherwise step
  // up to it the same way an underrun steps down.
  rise(out) {
    for (let i = 0; i < out.length && this.fadeIn > 0; i++) {
      const done = this.ramp - this.fadeIn;
      out[i] *= 0.5 * (1 - Math.cos((Math.PI * (done + 1)) / this.ramp));
      this.fadeIn--;
    }
  }

  // murmur adds the noise of a pause. It comes in over a tenth of a second, so
  // that a short stall is not filled, and is gone a hundredth after the voice is
  // back.
  murmur(out) {
    const on = this.comfort && !this.primed;
    if (!on && this.noiseGain === 0) return;
    const step = on ? 10 / sampleRate : -100 / sampleRate;
    // Evenly spread from -1 to 1 has a variance of a third, and the filter
    // multiplies it by 1 / (1 - DULL * DULL).
    const scale = this.room * Math.sqrt(3 * (1 - DULL * DULL));
    for (let i = 0; i < out.length; i++) {
      this.noiseGain = Math.min(1, Math.max(0, this.noiseGain + step));
      this.noise = this.noise * DULL + (Math.random() * 2 - 1) * scale;
      out[i] += this.noise * this.noiseGain;
    }
  }

  report() {
    this.port.postMessage({
      stat: true,
      playing: this.primed, // if not, the queue says nothing about the delay
      queued: this.queue.length,
      underruns: this.underruns,
      shed: this.shed,
      dropped: this.dropped,
    });
  }

  process(inputs, outputs) {
    const out = outputs[0][0];
    if (!out) return true;
    this.play(out);
    this.murmur(out);
    return true;
  }

  play(out) {
    this.quanta++;
    if (this.quanta % this.statEvery === 0) this.report();

    if (this.cooldown > 0) this.cooldown--;
    if (this.queue.length > this.high && this.cooldown === 0) {
      this.dropQuietest();
      this.cooldown = this.shedEvery;
    }

    if (!this.primed) {
      out.fill(0);
      return;
    }

    let written = 0;
    while (written < out.length) {
      if (!this.current) {
        if (this.queue.length === 0) {
          // Nothing left: fade into silence and refill before starting again.
          if (this.fadeIn > 0) this.rise(out);
          if (written > 0) this.last = out[written - 1];
          this.conceal(out, written);
          this.primed = false;
          this.underruns++;
          this.room = Math.min(LOUDEST, Math.max(SOFTEST, BELOW * Math.min(...this.recent)));
          this.report();
          return;
        }
        this.current = this.queue.shift();
        this.offset = 0;
      }
      const take = Math.min(out.length - written, this.current.length - this.offset);
      out.set(this.current.subarray(this.offset, this.offset + take), written);
      written += take;
      this.offset += take;
      if (this.offset >= this.current.length) this.current = null;
    }

    if (this.fadeIn > 0) this.rise(out);
    this.last = out[out.length - 1];
  }
}

registerProcessor('playback-processor', PlaybackProcessor);
