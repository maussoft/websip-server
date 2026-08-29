// Turns the 128 sample render quanta the audio graph delivers into the fixed
// size frames the Opus encoder wants, and posts each one to the main thread.
class CaptureProcessor extends AudioWorkletProcessor {
  constructor(options) {
    super();
    const opts = options.processorOptions || {};
    this.frameSize = opts.frameSize || 960;
    this.buf = new Float32Array(this.frameSize);
    this.used = 0;
  }

  process(inputs) {
    const channel = inputs[0] && inputs[0][0];
    // A disconnected or silent input gives no channel data at all.
    if (!channel) return true;

    let read = 0;
    while (read < channel.length) {
      const take = Math.min(this.frameSize - this.used, channel.length - read);
      this.buf.set(channel.subarray(read, read + take), this.used);
      this.used += take;
      read += take;
      if (this.used === this.frameSize) {
        const frame = this.buf.slice();
        this.port.postMessage(frame, [frame.buffer]);
        this.used = 0;
      }
    }
    return true;
  }
}

registerProcessor('capture-processor', CaptureProcessor);
