// Being told about a call or a message while the page is closed.

const supported = () => window.isSecureContext && 'serviceWorker' in navigator &&
  'PushManager' in window && 'Notification' in window;

function keyBytes(text) {
  const raw = atob(text.replace(/-/g, '+').replace(/_/g, '/') + '='.repeat((4 - (text.length % 4)) % 4));
  return Uint8Array.from(raw, (c) => c.charCodeAt(0));
}

const sameKey = (stored, wanted) => {
  const a = new Uint8Array(stored || 0);
  return a.length === wanted.length && a.every((b, i) => b === wanted[i]);
};

export class Push {
  // woken is called when a notification came in while the page was there. late
  // tells whether the call it is about has been answered or is over.
  constructor(device, woken, late) {
    this.device = device;
    this.woken = woken;
    this.late = late;
    this.worker = null;
    this.failed = null; // why it does not work
  }

  // state is 'unsupported', 'denied', 'ask' or 'on', or 'failed' when it should
  // work and does not.
  state() {
    if (!supported()) return 'unsupported';
    if (Notification.permission === 'denied') return 'denied';
    if (Notification.permission !== 'granted') return 'ask';
    return this.failed ? 'failed' : 'on';
  }

  async register() {
    if (!supported()) return;
    this.worker = await navigator.serviceWorker.register('/sw.js');
    this.worker.update().catch(() => {});
    navigator.serviceWorker.addEventListener('message', (e) => {
      if (!e.data || e.data.type !== 'pushed') return;
      if (e.ports[0]) e.ports[0].postMessage(this.late(e.data.call));
      this.woken();
    });
  }

  // ask has to come from a click.
  async ask() {
    if (!supported()) return;
    if (await Notification.requestPermission() === 'granted') await this.arrange();
  }

  // arrange is done on every login, which heals whatever either side lost.
  async arrange() {
    try {
      await this.subscribe();
      this.failed = null;
    } catch (e) {
      this.failed = e;
      throw e;
    }
  }

  async subscribe() {
    if (!this.worker || Notification.permission !== 'granted') return;
    const res = await fetch('/api/push/key');
    if (!res.ok) throw new Error('this server does not send notifications');
    const key = keyBytes((await res.json()).key);
    const worker = await this.active();
    let sub = await this.worker.pushManager.getSubscription();
    if (sub && !sameKey(sub.options.applicationServerKey, key)) {
      await sub.unsubscribe();
      sub = null;
    }
    if (!sub) sub = await this.worker.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: key });
    const sent = await fetch('/api/push/subscribe', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ device: this.device, subscription: sub.toJSON() }),
    });
    if (!sent.ok) throw new Error('the server refused the subscription');
    // The browser may replace a subscription while no page is open.
    worker.postMessage({ type: 'device', device: this.device });
  }

  active() {
    const w = this.worker.active || this.worker.waiting || this.worker.installing;
    if (w.state === 'activated') return w;
    return new Promise((done) => {
      w.addEventListener('statechange', () => { if (w.state === 'activated') done(w); });
    });
  }

  // forget ends it for an account that is gone.
  async forget() {
    const sub = this.worker && await this.worker.pushManager.getSubscription();
    if (sub) await sub.unsubscribe();
    if (this.worker && this.worker.active) this.worker.active.postMessage({ type: 'forget' });
  }

  // show puts up a notification from the page itself, for one that is open and
  // not being looked at.
  async show(title, body, tag) {
    if (this.worker && supported() && Notification.permission === 'granted') {
      await this.worker.showNotification(title, { body, tag, icon: '/icon.svg' });
    }
  }

  async hush(tag) {
    if (!this.worker) return;
    for (const n of await this.worker.getNotifications({ tag })) n.close();
  }
}
