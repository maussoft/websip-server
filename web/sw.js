// The service worker. It is here to say that somebody calls or has written
// while the page is closed, and it keeps nothing but the id of this device.

const HOME = new URL('/', self.location.origin).href;
const STORE = 'websip-device';

self.addEventListener('install', () => self.skipWaiting());
self.addEventListener('activate', (e) => e.waitUntil(self.clients.claim()));

self.addEventListener('push', (event) => event.waitUntil(pushed(event.data)));

async function pushed(data) {
  let notice = {};
  try {
    notice = data ? data.json() : {};
  } catch (e) {
    // A push that cannot be read is still a reason to look.
  }
  try {
    // A page whose connection was lost hears from this that it is wanted.
    for (const page of await pages()) page.postMessage({ type: 'pushed' });
  } catch (e) {
    // Whatever is wrong there, somebody is still calling.
  }
  // Also with a page open. Whether anybody is looking at it cannot be told from
  // here: a phone reports an app in a pocket as visible.
  await self.registration.showNotification(title(notice), {
    body: notice.test ? 'A call or a message looks like this.' : who(notice),
    tag: notice.message ? 'message-' + notice.number : 'call',
    renotify: true,
    requireInteraction: !notice.message && !notice.test,
    vibrate: notice.message || notice.test ? [200] : [400, 200, 400, 200, 400],
    icon: '/icon.svg',
  });
}

function title(notice) {
  if (notice.test) return 'Notifications are working';
  return notice.message ? 'New message' : 'Incoming call';
}

function who(notice) {
  // Of somebody who has an account here the number is not for showing.
  const number = notice.message ? '' : notice.number;
  const somebody = notice.name && number ? notice.name + ' (' + number + ')' : notice.name || number || 'Somebody';
  return notice.to ? somebody + ', ' + notice.to : somebody;
}

async function pages() {
  const all = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
  return all.filter((c) => c.url.startsWith(HOME));
}

self.addEventListener('notificationclick', (event) => {
  event.notification.close();
  event.waitUntil(pages().then(([page]) => (page ? page.focus() : self.clients.openWindow(HOME))));
});

self.addEventListener('message', (event) => {
  const m = event.data || {};
  if (m.type === 'device') event.waitUntil(remember(m.device));
  if (m.type === 'forget') event.waitUntil(caches.delete(STORE));
});

async function remember(device) {
  const cache = await caches.open(STORE);
  await cache.put('/device', new Response(device));
}

// A browser may replace a subscription with no page open. Without this nothing
// would ring again until somebody looks.
self.addEventListener('pushsubscriptionchange', (event) => event.waitUntil(rearrange(event)));

async function rearrange(event) {
  const cache = await caches.open(STORE);
  const stored = await cache.match('/device');
  if (!stored) return;
  const device = await stored.text();
  let sub = event.newSubscription;
  if (!sub) {
    const res = await fetch('/api/push/key');
    if (!res.ok) return;
    const { key } = await res.json();
    sub = await self.registration.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: key });
  }
  await fetch('/api/push/subscribe', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ device, subscription: sub.toJSON() }),
  });
}
