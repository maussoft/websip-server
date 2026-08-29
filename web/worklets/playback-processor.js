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
class PlaybackProcessor extends AudioWorkletProcessor {
  constructor(options) {
    super();
    const opts = options.processorOptions || {};
    this.target = opts.targetFrames || 3;   // frames to hold before starting
    this.high = opts.highFrames || this.target + 2; // shed above this
    this.max = opts.maxFrames || 25;        // hard cap, a last resort
    this.statEvery = opts.statEvery || 375; // render quanta between reports
    this.shedEvery = opts.shedEvery || 75;  // quanta between sheds, about 200ms

    this.queue = [];
    this.current = null;
    this.offset = 0;
    this.primed = false;
    this.underruns = 0;
    this.shed = 0;
    this.quanta = 0;
    this.cooldown = 0;

    this.port.onmessage = (e) => {
      if (e.data === 'reset') {
        this.queue.length = 0;
        this.current = null;
        this.offset = 0;
        this.primed = false;
        return;
      }
      this.queue.push(e.data);
      if (this.queue.length > this.max) {
        // Far too late to be useful: drop the oldest rather than grow further.
        this.queue.splice(0, this.queue.length - this.max);
      }
      if (!this.primed && this.queue.length >= this.target) this.primed = true;
    };
  }

  // dropQuietest removes one frame to give back 20 ms of delay, choosing the
  // quietest one queued so the seam lands in a pause rather than mid syllable.
  dropQuietest() {
    let pick = 0;
    let quietest = Infinity;
    for (let i = 0; i < this.queue.length; i++) {
      const frame = this.queue[i];
      let energy = 0;
      // Sampling every eighth value is plenty to tell speech from silence.
      for (let j = 0; j < frame.length; j += 8) energy += frame[j] * frame[j];
      if (energy < quietest) {
        quietest = energy;
        pick = i;
      }
    }
    this.queue.splice(pick, 1);
    this.shed++;
  }

  report() {
    this.port.postMessage({
      stat: true,
      queued: this.queue.length,
      underruns: this.underruns,
      shed: this.shed,
    });
  }

  process(inputs, outputs) {
    const out = outputs[0][0];
    if (!out) return true;

    this.quanta++;
    if (this.quanta % this.statEvery === 0) this.report();

    if (this.cooldown > 0) this.cooldown--;
    if (this.queue.length > this.high && this.cooldown === 0) {
      this.dropQuietest();
      this.cooldown = this.shedEvery;
    }

    if (!this.primed) {
      out.fill(0);
      return true;
    }

    let written = 0;
    while (written < out.length) {
      if (!this.current) {
        if (this.queue.length === 0) {
          // Nothing left: play silence and refill before starting again.
          out.fill(0, written);
          this.primed = false;
          this.underruns++;
          this.report();
          return true;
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
    return true;
  }
}

registerProcessor('playback-processor', PlaybackProcessor);
