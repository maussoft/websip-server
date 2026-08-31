// A service worker environment thin enough to run web/sw.js and thick enough
// that it cannot tell.
//
// The worker is the one part of this program that runs with no page anywhere,
// which is why it is driven directly here rather than through the dialer. What
// it decides cannot be seen from either end: the page does not know a push
// arrived, and the server does not know what was done with one.
const fs = require('fs');
const WEB = require('path').join(__dirname, 'web');

const ORIGIN = 'https://ws.test';
const PHONE = '0123456789abcdef0123456789abcdef';
const PAGE = ORIGIN + '/';
const VAPID = 'BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8';

// windowClient is a page as the worker sees one: an address, whether anybody
// is looking at it, and a letterbox.
function windowClient(url, opts = {}) {
  const c = {
    url,
    focused: opts.focused === true,
    visibilityState: opts.visibility || 'hidden',
    messages: [],
    gotFocus: false,
    postMessage(m) { c.messages.push(m); },
    focus() { c.gotFocus = true; return c; },
  };
  return c;
}

function boot() {
  const w = {
    listeners: {}, shown: [], opened: [], fetched: [],
    clients: [], failMatchAll: false, subscribed: null, store: new Map(),
  };

  global.self = {
    addEventListener(type, fn) { (w.listeners[type] = w.listeners[type] || []).push(fn); },
    location: { origin: ORIGIN },
    skipWaiting() {},
    clients: {
      async matchAll() {
        if (w.failMatchAll) throw new Error('the browser would not say');
        return w.clients;
      },
      async openWindow(url) { w.opened.push(url); return windowClient(url); },
      async claim() {},
    },
    registration: {
      async showNotification(title, options) { w.shown.push({ title, ...options }); },
      async getNotifications({ tag } = {}) {
        return (w.notifications || []).filter((n) => !tag || n.tag === tag);
      },
      pushManager: {
        async subscribe(options) {
          w.subscribed = options;
          return {
            endpoint: 'https://push.test/new',
            toJSON: () => ({ endpoint: 'https://push.test/new', keys: { p256dh: 'p', auth: 'a' } }),
          };
        },
      },
    },
  };

  global.caches = {
    async open() {
      return {
        async match(key) { return w.store.has(key) ? new Response(w.store.get(key)) : undefined; },
        async put(key, res) { w.store.set(key, await res.text()); },
        async delete(key) { return w.store.delete(key); },
      };
    },
  };

  global.fetch = async (url, init) => {
    w.fetched.push({ url, body: init && init.body ? JSON.parse(init.body) : null });
    if (url === '/api/push/key') return { ok: true, json: async () => ({ key: VAPID }) };
    return { ok: true, status: 204 };
  };

  delete require.cache[require.resolve(WEB + '/sw.js')];
  require(WEB + '/sw.js');
  return w;
}

// fire delivers an event and waits for whatever the worker asked to keep alive,
// which is where all of its work actually happens.
async function fire(w, type, event) {
  const pending = [];
  const e = Object.assign({ waitUntil: (p) => pending.push(p) }, event);
  for (const fn of w.listeners[type] || []) fn(e);
  await Promise.all(pending);
}

const pushEvent = (call) => ({ data: { json: () => call } });
const INCOMING = {
  phone: PHONE, name: 'Test Caller', number: '0612345678', to: 'Front desk', url: '/',
};

let failures = 0;
function check(name, ok, detail) {
  console.log((ok ? 'ok   ' : 'FAIL ') + name + (detail ? '  (' + detail + ')' : ''));
  if (!ok) failures++;
}

(async () => {
  // ---- nobody has the page open ------------------------------------------
  let w = boot();
  await fire(w, 'push', pushEvent(INCOMING));
  check('a call with no page open puts up a notification', w.shown.length === 1,
        String(w.shown.length));
  check('and it says what it is', w.shown[0] && w.shown[0].title === 'Incoming phone call',
        w.shown[0] && w.shown[0].title);
  check('and who it is from, because "something is ringing" is not worth a screen',
        w.shown[0] && w.shown[0].body.split('\n')[0] === 'from: Test Caller (0612345678)',
        w.shown[0] && JSON.stringify(w.shown[0].body));
  check('and which line it came in on, which is the other half of the decision',
        w.shown[0] && w.shown[0].body.split('\n')[1] === 'to: Front desk',
        w.shown[0] && JSON.stringify(w.shown[0].body));
  check('and tapping it will lead back to the telephone',
        w.shown[0] && w.shown[0].data.url === PAGE, w.shown[0] && w.shown[0].data.url);

  // ---- the page is open ---------------------------------------------------
  // Whatever the page looks like from out here, the notification goes up. Two
  // readings of a client's focus and visibility have now both been wrong in
  // the direction that loses the call, and a notice for a call already on
  // screen costs a glance where the other way costs the call.
  w = boot();
  const backgrounded = windowClient(PAGE, { focused: false, visibility: 'visible' });
  w.clients = [backgrounded];
  await fire(w, 'push', pushEvent(INCOMING));
  check('a page in the background is notified even when it calls itself visible',
        w.shown.length === 1, String(w.shown.length));
  check('and it is told as well, so its own log knows what happened',
        backgrounded.messages.length === 1 &&
        backgrounded.messages[0].type === 'push-ring',
        JSON.stringify(backgrounded.messages[0]));

  w = boot();
  const watching = windowClient(PAGE, { focused: true, visibility: 'visible' });
  w.clients = [watching];
  await fire(w, 'push', pushEvent(INCOMING));
  check('and so is a page that looks like somebody is watching it',
        w.shown.length === 1, String(w.shown.length));
  check('which is told too, so it can pick the call up',
        watching.messages.length === 1, JSON.stringify(watching.messages[0]));

  // ---- the page saying the call is over -----------------------------------
  // Taking it down again is the page's to decide, because the page is the only
  // one that knows whether the call is still ringing.
  w = boot();
  const hushed = [];
  await fire(w, 'push', pushEvent(INCOMING));
  w.notifications = w.shown.map((n) => ({ tag: n.tag, close() { hushed.push(n.tag); } }));
  await fire(w, 'message', { data: { type: 'push-answered' } });
  check('a call that stopped ringing takes its notification down with it',
        hushed.length === 1 && hushed[0] === 'incoming-call', JSON.stringify(hushed));

  // ---- a page somewhere else on the site ----------------------------------
  w = boot();
  w.clients = [windowClient(ORIGIN + '/somewhere/else', { focused: true, visibility: 'visible' })];
  await fire(w, 'push', pushEvent(INCOMING));
  check('a page that is not the telephone is told nothing about the call',
        w.shown.length === 1 && w.clients[0].messages.length === 0,
        String(w.clients[0].messages.length));

  // ---- the same page, wearing a query string ------------------------------
  w = boot();
  const withQuery = windowClient(PAGE + '?keep=1#x', { focused: true, visibility: 'visible' });
  w.clients = [withQuery];
  await fire(w, 'push', pushEvent(INCOMING));
  check('what trails off the end of the url does not make it another page',
        withQuery.messages.length === 1, String(withQuery.messages.length));

  // ---- the browser refuses to say -----------------------------------------
  w = boot();
  w.failMatchAll = true;
  await fire(w, 'push', pushEvent(INCOMING));
  check('a browser that will not list its windows still gets a notification',
        w.shown.length === 1, String(w.shown.length));

  // ---- a push with nothing readable in it ---------------------------------
  w = boot();
  await fire(w, 'push', { data: { json() { throw new Error('not json'); } } });
  check('a push that cannot be read is still a reason to look',
        w.shown.length === 1 && w.shown[0].body === 'from: someone',
        w.shown[0] && w.shown[0].body);

  // ---- the test from the opening screen -----------------------------------
  // It has to appear even with that screen in front of you: somebody is
  // standing there to find out whether a notification shows up at all, and
  // "you can already see the page" is the one answer that tells them nothing.
  w = boot();
  const settings = windowClient(PAGE, { focused: true, visibility: 'visible' });
  w.clients = [settings];
  await fire(w, 'push', pushEvent({ phone: PHONE, url: '/', test: true }));
  check('the test notification shows with the opening screen in front of you',
        w.shown.length === 1, String(w.shown.length));
  check('and says what it is rather than announcing a call that is not coming',
        w.shown[0] && w.shown[0].title === 'Notifications are working',
        w.shown[0] && w.shown[0].title);
  check('and does not sit on the screen waiting to be answered',
        w.shown[0] && w.shown[0].requireInteraction === false,
        String(w.shown[0] && w.shown[0].requireInteraction));

  // ---- tapping it ---------------------------------------------------------
  w = boot();
  const open = windowClient(PAGE);
  w.clients = [open];
  let closed = false;
  await fire(w, 'notificationclick', {
    notification: { data: { url: PAGE }, close() { closed = true; } },
  });
  check('tapping the notification brings the page that is already open forward',
        open.gotFocus && w.opened.length === 0, String(open.gotFocus));
  check('and takes the notification down with it', closed, String(closed));

  w = boot();
  await fire(w, 'notificationclick', {
    notification: { data: { url: PAGE }, close() {} },
  });
  check('with nothing open it opens the telephone itself',
        w.opened.length === 1 && w.opened[0] === PAGE, w.opened[0]);

  // ---- the browser replacing a subscription behind everyone's back --------
  w = boot();
  await fire(w, 'message', { data: { type: 'push-phone', phone: PHONE } });
  await fire(w, 'pushsubscriptionchange', { oldSubscription: null, newSubscription: null });
  const sent = w.fetched.find((f) => f.url === '/api/push/subscribe');
  check('a subscription the browser replaced is arranged again from the worker',
        !!sent && sent.body.phone === PHONE &&
        sent.body.subscription.endpoint === 'https://push.test/new',
        JSON.stringify(sent && sent.body.phone));
  check('and it subscribes with the key the server signs with',
        !!w.subscribed && w.subscribed.userVisibleOnly === true &&
        w.subscribed.applicationServerKey.length === 65,
        w.subscribed && String(w.subscribed.applicationServerKey.length));

  // A telephone the page asked to be forgotten is not resubscribed, or
  // switching notifications off would quietly switch itself back on.
  w = boot();
  await fire(w, 'message', { data: { type: 'push-phone', phone: PHONE } });
  await fire(w, 'message', { data: { type: 'push-forget' } });
  await fire(w, 'pushsubscriptionchange', { oldSubscription: null, newSubscription: null });
  check('a telephone that was switched off stays off',
        !w.fetched.some((f) => f.url === '/api/push/subscribe'),
        JSON.stringify(w.fetched.map((f) => f.url)));

  console.log(failures ? '\n' + failures + ' failure(s)' : '\nall checks passed');
  process.exit(failures ? 1 : 0);
})();
