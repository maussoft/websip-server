// The sounds of a telephone: ringing here, ringing over there, and busy.
//
// A browser will not let a page that nobody has touched make a sound, so the
// first touch of any kind arms it. Asking before that does not fail but hangs,
// which is why nothing here waits for resume() for long.

const CADENCE = {
  // What the caller hears: the European tone, one second in five.
  ringback: { period: 5.0, bursts: [[0, 1.0]], peak: 0.16 },
  incoming: { period: 3.2, bursts: [[0, 0.45], [0.65, 0.45]], bell: true, peak: 0.22 },
  busy: { period: 1.0, bursts: [[0, 0.5]], peak: 0.16 },
};

export class Ringer {
  constructor() {
    this.ctx = null;
    this.wanted = null;
    this.gain = null;
    this.running = [];
    this.timer = null;
    const arm = () => this.ready().then((ok) => { if (ok) this.sound(); });
    for (const type of ['pointerdown', 'keydown']) addEventListener(type, arm, { passive: true });
  }

  async ready() {
    if (!this.ctx) this.ctx = new AudioContext();
    if (this.ctx.state === 'suspended') {
      // A slow device still gets to ring, when it is there.
      const running = this.ctx.resume().then(() => this.sound()).catch(() => {});
      await Promise.race([running, new Promise((r) => setTimeout(r, 250))]);
    }
    return this.ctx.state === 'running';
  }

  // play sounds 'incoming', 'ringback' or 'busy' until told otherwise, and
  // null is silence.
  play(kind) {
    if (kind === this.wanted) return;
    this.wanted = kind;
    this.silence();
    if (kind) this.ready().then((ok) => { if (ok) this.sound(); });
  }

  silence() {
    clearInterval(this.timer);
    this.timer = null;
    for (const osc of this.running) osc.stop();
    this.running = [];
    if (this.gain) this.gain.disconnect();
    this.gain = null;
  }

  sound() {
    if (!this.wanted || this.gain) return;
    const c = this.ctx;
    const cadence = CADENCE[this.wanted];
    this.gain = c.createGain();
    this.gain.gain.value = 0;
    this.gain.connect(c.destination);
    this.voice(cadence.bell);

    const level = this.gain.gain;
    const schedule = () => {
      const base = c.currentTime + 0.02;
      for (const [at, length] of cadence.bursts) {
        const on = base + at;
        level.setValueAtTime(0, on);
        level.linearRampToValueAtTime(cadence.peak, on + (cadence.bell ? 0.008 : 0.02));
        // A bell that was struck dies away, and a tone does not.
        if (cadence.bell) level.exponentialRampToValueAtTime(cadence.peak * 0.28, on + length);
        else level.setValueAtTime(cadence.peak, on + length - 0.02);
        level.linearRampToValueAtTime(0, on + length + 0.012);
      }
    };
    schedule();
    this.timer = setInterval(schedule, cadence.period * 1000);
  }

  voice(bell) {
    const c = this.ctx;
    const osc = (hz, to) => {
      const o = c.createOscillator();
      o.frequency.value = hz;
      o.connect(to);
      o.start();
      this.running.push(o);
    };
    const gain = (value, to) => {
      const g = c.createGain();
      g.gain.value = value;
      g.connect(to);
      return g;
    };
    if (!bell) {
      osc(425, this.gain);
      return;
    }
    // A striker bouncing between two gongs: a fast warble over a few partials.
    const warble = gain(0.45, this.gain);
    osc(21, gain(0.45, warble.gain));
    for (const [hz, weight] of [[1046, 0.6], [1318, 0.4], [2093, 0.12]]) osc(hz, gain(weight, warble));
  }
}
