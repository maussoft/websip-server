// The one connection to the server: requests and their answers, and coming back
// after it was lost. What the messages mean is not known here. See PROTOCOL.md.

export const VERSION = 4;

// PATIENCE is how long an answer may take before the connection is taken for
// dead. A browser does not say that a network has gone, and a write into one
// succeeds.
const PATIENCE = 25000;

export class Refusal extends Error {
  constructor(answer) {
    super(answer.text || 'something went wrong');
    this.code = answer.code;
    this.answer = answer;
  }
}

export class Connection {
  // on has: hello(message), message(message), audio(buffer), lost(), taken()
  // and outdated().
  constructor(url, on, Socket = globalThis.WebSocket) {
    this.url = url;
    this.on = on;
    this.Socket = Socket;
    this.socket = null;
    this.open = false;
    this.stopped = true;
    this.nextId = 1;
    this.asked = new Map();
    this.delay = 1000;
    this.timer = null;
  }

  start() {
    this.stopped = false;
    if (!this.socket) this.connect();
  }

  stop() {
    this.stopped = true;
    clearTimeout(this.timer);
    this.timer = null;
    const socket = this.socket;
    this.drop();
    if (socket) socket.close();
  }

  // wake tries now, instead of after whatever delay it was waiting for.
  wake() {
    if (this.stopped || this.socket) return;
    clearTimeout(this.timer);
    this.delay = 1000;
    this.connect();
  }

  connect() {
    this.timer = null;
    const socket = new this.Socket(this.url);
    socket.binaryType = 'arraybuffer';
    this.socket = socket;
    // A socket that has been given up on may still say things.
    const current = (f) => (e) => { if (this.socket === socket) f(e); };
    socket.onmessage = current((e) => {
      if (typeof e.data === 'string') this.heard(JSON.parse(e.data));
      else this.on.audio(e.data);
    });
    socket.onclose = current((e) => {
      this.drop();
      if (e.reason === 'logged in again') {
        // Another window of this browser. Coming back by itself would have the
        // two taking the account from each other for ever.
        this.stopped = true;
        this.on.taken();
        return;
      }
      this.retry();
    });
  }

  retry() {
    if (this.stopped || this.timer) return;
    this.timer = setTimeout(() => this.connect(), this.delay);
    this.delay = Math.min(this.delay * 2, 10000);
  }

  // drop lets go of the socket and tells everybody who was waiting for it.
  drop() {
    const was = this.open;
    this.socket = null;
    this.open = false;
    const asked = [...this.asked.values()];
    this.asked.clear();
    for (const a of asked) {
      clearTimeout(a.timer);
      a.reject(new Refusal({ code: 'offline', text: 'There is no connection to the server.' }));
    }
    if (was) this.on.lost();
  }

  heard(m) {
    if (m.type === 'hello') {
      if (m.version !== VERSION) {
        this.stopped = true;
        this.on.outdated();
        return;
      }
      this.open = true;
      this.delay = 1000;
      this.on.hello(m);
      return;
    }
    if (m.type !== 'ok' && m.type !== 'error') {
      this.on.message(m);
      return;
    }
    const a = this.asked.get(m.re);
    if (!a) return;
    this.asked.delete(m.re);
    clearTimeout(a.timer);
    if (m.type === 'ok') a.resolve(m);
    else a.reject(new Refusal(m));
  }

  // ask sends something that is answered.
  ask(m) {
    return new Promise((resolve, reject) => {
      if (!this.open) {
        reject(new Refusal({ code: 'offline', text: 'There is no connection to the server.' }));
        return;
      }
      const id = this.nextId++;
      const timer = setTimeout(() => {
        const socket = this.socket;
        this.drop();
        if (socket) socket.close();
        this.retry();
      }, PATIENCE);
      this.asked.set(id, { resolve, reject, timer });
      this.socket.send(JSON.stringify({ ...m, id }));
    });
  }

  // tell sends something that is not.
  tell(m) {
    if (this.open) this.socket.send(JSON.stringify(m));
  }

  // audio sends a frame, unless the socket is behind. What would queue there is
  // delay that never leaves the call again.
  audio(buffer, ceiling) {
    if (this.open && this.socket.bufferedAmount <= ceiling) this.socket.send(buffer);
  }
}
