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
  let late = false;
  try {
    late = (await Promise.all((await pages()).map((page) => tell(page, notice)))).includes(true);
  } catch (e) {
    // Whatever is wrong there, somebody is still calling.
  }
  if (late) {
    // A browser wants to see a notification for every push, so it gets one that
    // makes no sound and is gone at once.
    await self.registration.showNotification(title(notice), { body: who(notice), tag: 'call', silent: true, icon: '/icon.svg' });
    for (const n of await self.registration.getNotifications({ tag: 'call' })) n.close();
    return;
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

// tell lets a page know that it is wanted, for one whose connection was lost,
// and asks whether this is about a call that has been answered or is over. A
// push can take seconds, and must not ring in the middle of that call. A page
// that is asleep does not answer, and then it rings.
function tell(page, notice) {
  return new Promise((done) => {
    const { port1, port2 } = new MessageChannel();
    port1.onmessage = (e) => done(e.data === true);
    setTimeout(done, 300, false);
    page.postMessage({ type: 'pushed', call: notice.call }, [port2]);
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
