// The service worker. It exists for one reason: a telephone has to be able to
// ring a page that is not running.
//
// A push message arrives at this browser's own push service, which hands it to
// this worker even when every tab is shut. It is decrypted by the browser, the
// server having encrypted it to keys only this browser holds, and what comes
// out is the caller id. Tapping the notification opens the call, and from
// there the page takes over and the call is answered like any other.
//
// There is nothing cached here. The page is a boot log that wants to be the
// current one every time it is opened, and a stale copy of a telephone is
// worse than no telephone.

// One notification at a time. A second call replacing the first is right: the
// first one is not ringing any more.
const TAG = 'incoming-call';

// Where the rooms this browser wants to be told about are kept. A room outlives
// any page, because the whole point is being reachable with no page open, and a
// worker has no localStorage; the cache is the store that is left.
const STORE = 'push-rooms';
const STORE_KEY = '/rooms';
const MAX_ROOMS = 8;

self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', (e) => e.waitUntil(self.clients.claim()));

// ------------------------------------------------------------ the ringing --

self.addEventListener('push', (event) => event.waitUntil(ring(event.data)));

async function ring(data) {
  let call = {};
  try {
    call = data ? data.json() : {};
  } catch (e) {
    // A push with nothing readable in it is still a reason to look.
  }
  const url = new URL(call.url || '/', self.location.origin).href;

  // A page that is on screen rings by itself, with a sound and the caller in
  // front of you, which is better than a notification. Telling it is enough,
  // and a visible page is also what stops the browser adding a notice of its
  // own about a push that showed nothing.
  const open = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
  const watching = open.find((c) => c.visibilityState === 'visible' && c.url === url);
  if (watching) {
    watching.postMessage({ type: 'push-ring', call });
    return;
  }

  await self.registration.showNotification('Incoming call', {
    body: who(call),
    tag: TAG,
    renotify: true,
    requireInteraction: true,
    vibrate: [400, 200, 400, 200, 400],
    icon: '/icon.svg',
    badge: '/icon.svg',
    data: { url },
  });
}

// who is the caller id as a line of text, and "someone" when the network sent
// nothing to put there, which is common enough on a withheld number.
function who(call) {
  if (call.name && call.number) return call.name + ' (' + call.number + ')';
  return call.name || call.number || 'someone';
}

self.addEventListener('notificationclick', (event) => {
  event.notification.close();
  const url = (event.notification.data && event.notification.data.url) || '/';
  event.waitUntil(answer(new URL(url, self.location.origin).href));
});

// answer brings the call up: the page if it is already open somewhere, a new
// window if it is not.
async function answer(url) {
  const open = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
  for (const client of open) {
    if (client.url === url && 'focus' in client) return client.focus();
  }
  if (self.clients.openWindow) return self.clients.openWindow(url);
}

// ------------------------------------------------------- which rooms ring --

self.addEventListener('message', (event) => {
  const msg = event.data || {};
  if (msg.type === 'push-room') event.waitUntil(remember(msg.room));
  if (msg.type === 'push-forget') event.waitUntil(forget(msg.room));
});

async function rooms() {
  try {
    const cache = await caches.open(STORE);
    const stored = await cache.match(STORE_KEY);
    if (!stored) return [];
    const list = await stored.json();
    return Array.isArray(list) ? list : [];
  } catch (e) {
    return [];
  }
}

async function save(list) {
  const cache = await caches.open(STORE);
  await cache.put(STORE_KEY, new Response(JSON.stringify(list.slice(-MAX_ROOMS))));
}

async function remember(room) {
  if (!room) return;
  const list = await rooms();
  if (list.includes(room)) return;
  list.push(room);
  await save(list);
}

async function forget(room) {
  const list = await rooms();
  await save(list.filter((r) => r !== room));
}

// A browser may replace a subscription on its own, and it does not wait for a
// page to be open when it does. Nothing would ever ring again, so the new one
// is sent up from here, where the news actually arrives.
self.addEventListener('pushsubscriptionchange', (event) => event.waitUntil(rearrange(event)));

async function rearrange(event) {
  const list = await rooms();
  if (!list.length) return;

  let sub = event.newSubscription;
  if (!sub) {
    const res = await fetch('/api/push/key');
    if (!res.ok) return;
    const { key } = await res.json();
    sub = await self.registration.pushManager.subscribe({
      userVisibleOnly: true,
      applicationServerKey: bytes(key),
    });
  }
  for (const room of list) {
    await fetch('/api/push/subscribe', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ room, subscription: sub.toJSON() }),
    });
  }
}

// bytes turns the server's base64url key into what subscribe() wants, which is
// the raw point and not a string.
function bytes(b64) {
  const padded = b64.replace(/-/g, '+').replace(/_/g, '/') +
    '='.repeat((4 - (b64.length % 4)) % 4);
  const raw = atob(padded);
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
  return out;
}
