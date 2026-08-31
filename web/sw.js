// The service worker. It exists for one reason: a telephone has to be able to
// ring a page that is not running.
//
// A push message arrives at this browser's own push service, which hands it to
// this worker even when every tab is shut. It is decrypted by the browser, the
// server having encrypted it to keys only this browser holds, and what comes
// out is who the call is from and which line it came in on. Tapping the
// notification opens the telephone, and from there the page takes over and the
// call is answered like any other.
//
// There is nothing cached here. The page wants to be the current one every
// time it is opened, and a stale copy of a telephone is worse than none.

// One notification at a time. A second call replacing the first is right: the
// first one is not ringing any more.
const TAG = 'incoming-call';

// Which telephone this browser is. It outlives any page, because the whole
// point is being reachable with no page open, and a worker has no
// localStorage; the cache is the store that is left.
const STORE = 'push-phone';
const STORE_KEY = '/phone';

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

  let open = [];
  try {
    open = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
  } catch (e) {
    // Whatever went wrong asking, a call is still coming in. Everything below
    // this point has to end in a notification rather than in nothing.
  }
  const here = open.filter((c) => samePage(c.url, url));

  // The page is told, which is how one whose socket died while it was in the
  // background hears that a call is waiting, and it puts the push in the boot
  // log where it can be found afterwards.
  for (const client of here) {
    client.postMessage({ type: 'push-ring', call });
  }

  // And the notification always goes up.
  //
  // There was a check here that skipped it when a window looked like somebody
  // was watching it, on the grounds that such a page rings for itself and two
  // announcements of one call is one too many. A service worker cannot tell.
  // A backgrounded app on Android goes on reporting itself focused and visible
  // from a snapshot taken while it still was, so the check fired on exactly
  // the calls it existed to let through and the telephone stayed quiet in a
  // pocket. Both readings of that state were wrong the same way.
  //
  // The trade was never even. A notification for a call already on screen
  // costs a glance; the other way costs the call. So it always shows, and the
  // page takes it down the moment the call is answered or gone, which the page
  // knows for certain rather than having to infer it out here.
  const test = call.test === true;

  await self.registration.showNotification(
    test ? 'Notifications are working' : 'Incoming phone call', {
      // Three lines: what it is, who it is from, and which of this
      // telephone's lines is ringing. With more than one account the last of
      // those is half of what somebody needs before deciding to answer, and
      // the notification is often all they will see.
      body: test
        ? 'This is the test from the opening screen. A real call looks like this.'
        : lines(call),
      tag: test ? 'push-test' : TAG,
      renotify: true,
      // A call waits to be answered. A test has been answered by appearing.
      requireInteraction: !test,
      vibrate: test ? [200] : [400, 200, 400, 200, 400],
      icon: '/icon.svg',
      badge: '/icon.svg',
      data: { url },
    });
}

// samePage compares two URLs by where they point and not by what is trailing
// off the end of them. A page keeps whatever query and fragment it was opened
// with, and none of that changes which page it is.
function samePage(a, b) {
  try {
    const one = new URL(a), two = new URL(b);
    return one.origin === two.origin && one.pathname === two.pathname;
  } catch (e) {
    return a === b;
  }
}

// lines is the body of the notification: who the call is from, and which
// account it arrived on.
function lines(call) {
  const out = ['from: ' + who(call)];
  if (call.to) out.push('to: ' + call.to);
  return out.join('\n');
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
    if (samePage(client.url, url) && 'focus' in client) return client.focus();
  }
  if (self.clients.openWindow) return self.clients.openWindow(url);
}

// --------------------------------------------------- which telephone rings --

self.addEventListener('message', (event) => {
  const msg = event.data || {};
  if (msg.type === 'push-phone') event.waitUntil(remember(msg.phone));
  if (msg.type === 'push-forget') event.waitUntil(forget());
  // The call was answered, or it stopped ringing. Whether the notification is
  // still worth having is the page's to say, because the page is the one that
  // knows; out here it would only be guesswork again.
  if (msg.type === 'push-answered') event.waitUntil(hush());
});

// hush takes down the notification for a call that is no longer ringing.
async function hush() {
  try {
    const up = await self.registration.getNotifications({ tag: TAG });
    for (const note of up) note.close();
  } catch (e) {
    // A browser that will not list them times them out on its own.
  }
}

async function phone() {
  try {
    const cache = await caches.open(STORE);
    const stored = await cache.match(STORE_KEY);
    if (!stored) return '';
    const id = await stored.text();
    return typeof id === 'string' ? id : '';
  } catch (e) {
    return '';
  }
}

async function remember(id) {
  if (!id) return;
  const cache = await caches.open(STORE);
  await cache.put(STORE_KEY, new Response(id));
}

async function forget() {
  try {
    const cache = await caches.open(STORE);
    await cache.delete(STORE_KEY);
  } catch (e) {
    // Nothing stored is the state that was wanted anyway.
  }
}

// A browser may replace a subscription on its own, and it does not wait for a
// page to be open when it does. Nothing would ever ring again, so the new one
// is sent up from here, where the news actually arrives.
self.addEventListener('pushsubscriptionchange', (event) => event.waitUntil(rearrange(event)));

async function rearrange(event) {
  const id = await phone();
  if (!id) return;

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
  await fetch('/api/push/subscribe', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({ phone: id, subscription: sub.toJSON() }),
  });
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
