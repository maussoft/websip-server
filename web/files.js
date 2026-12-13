// One file on its way, straight from one client to the other as far as the
// server can tell: it passes sealed pieces on and has no key to them. Neither
// side can tell whether the server handed over the right keys, so the page must
// not claim more than that. See PROTOCOL.md.

// PIECE is what fits in a message of 4 KiB with the seal behind it. It is small,
// because a call has to wait for a piece that is on its way.
export const PIECE = 4096 - 16;
const AHEAD = 1 << 18; // what may be waiting on the socket
const FOLD = 16 << 20; // how much is held before the browser may put it on disk

const b64 = (buf) => btoa(String.fromCharCode(...new Uint8Array(buf)))
  .replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
const unb64 = (s) => Uint8Array.from(atob(s.replace(/-/g, '+').replace(/_/g, '/')), (c) => c.charCodeAt(0));

// newKeys makes the pair for one file. A browser without X25519 throws.
export async function newKeys() {
  const pair = await crypto.subtle.generateKey({ name: 'X25519' }, false, ['deriveBits']);
  return { pub: b64(await crypto.subtle.exportKey('raw', pair.publicKey)), secret: pair.privateKey };
}

// fileKey is the same on both sides. It depends on both public halves, in the
// order sender, receiver, and on the file.
async function fileKey(mine, theirs, sending, file) {
  const other = await crypto.subtle.importKey('raw', unb64(theirs), { name: 'X25519' }, false, []);
  const shared = await crypto.subtle.deriveBits({ name: 'X25519', public: other }, mine.secret, 256);
  const base = await crypto.subtle.importKey('raw', shared, 'HKDF', false, ['deriveKey']);
  const salt = new Uint8Array(64);
  salt.set(unb64(sending ? mine.pub : theirs), 0);
  salt.set(unb64(sending ? theirs : mine.pub), 32);
  return crypto.subtle.deriveKey(
    { name: 'HKDF', hash: 'SHA-256', salt, info: new TextEncoder().encode('websip file ' + file) },
    base, { name: 'AES-GCM', length: 256 }, false, ['encrypt', 'decrypt'],
  );
}

// seal is the nonce of a piece: which one it is, and whether it is the last. A
// piece that is missing, swapped or cut off does not open with the one that is
// expected there.
function seal(i, last) {
  const iv = new Uint8Array(12);
  iv[0] = last ? 1 : 0;
  new DataView(iv.buffer).setUint32(8, i);
  return { name: 'AES-GCM', iv };
}

const pieces = (size) => Math.max(1, Math.ceil(size / PIECE));
const pause = (ms) => new Promise((r) => setTimeout(r, ms));

// join opens the connection, says who it is with the token, and resolves when
// the server closes it because all has arrived.
function join(url, token, Socket) {
  const socket = new Socket(url);
  socket.binaryType = 'arraybuffer';
  const opened = new Promise((resolve) => {
    socket.onopen = () => { socket.send(token); resolve(); };
  });
  const finished = new Promise((resolve, reject) => {
    socket.onclose = (e) => (e.reason === 'done' ? resolve() : reject(new Error(e.reason || 'the connection was lost')));
  });
  finished.catch(() => {}); // somebody else may be told first
  return { socket, opened, finished };
}

// Sending and receiving both return a promise, of the Blob for the receiver and
// of nothing for the sender, and stop(). rate is in bits per second, with 0 for
// no limit. The server keeps to it as well, but what it does not take yet would
// still fill the line of the sender.
export function sendFile({ url, token, blob, keys, theirs, file, progress, rate = 0, Socket = globalThis.WebSocket }) {
  const { socket, opened, finished } = join(url, token, Socket);
  const work = async () => {
    const key = await fileKey(keys, theirs, true, file);
    await opened;
    const n = pieces(blob.size);
    const began = performance.now();
    for (let i = 0; i < n; i++) {
      // Counted from the beginning, because the timers of a page that is not
      // being looked at are late.
      const early = rate ? began + i * (PIECE + 16) * 8000 / rate - performance.now() : 0;
      if (early > 0) await pause(early);
      while (socket.bufferedAmount > AHEAD) {
        progress(i * PIECE - socket.bufferedAmount);
        await pause(20);
      }
      const plain = await blob.slice(i * PIECE, (i + 1) * PIECE).arrayBuffer();
      const piece = await crypto.subtle.encrypt(seal(i, i === n - 1), key, plain);
      if (socket.readyState !== 1) return; // finished says why
      socket.send(piece);
      progress(Math.min((i + 1) * PIECE, blob.size) - socket.bufferedAmount);
    }
    while (socket.readyState === 1 && socket.bufferedAmount > 0) {
      progress(blob.size - socket.bufferedAmount);
      await pause(50);
    }
  };
  // finished goes last: the receiver decides when it is done.
  const done = Promise.race([finished, work().then(() => finished)]).finally(() => socket.close());
  return { done, stop: () => socket.close() };
}

export function receiveFile({ url, token, size, keys, theirs, file, progress, Socket = globalThis.WebSocket }) {
  const { socket, finished } = join(url, token, Socket);
  const n = pieces(size);
  let i = 0;
  let got = 0;
  let parts = [];
  let held = 0;
  const work = new Promise((resolve, reject) => {
    const key = fileKey(keys, theirs, false, file);
    let turn = Promise.resolve();
    const take = async (data) => {
      if (i >= n || !(data instanceof ArrayBuffer)) throw new Error('more arrived than was offered');
      const last = i === n - 1;
      const plain = await crypto.subtle.decrypt(seal(i, last), await key, data)
        .catch(() => { throw new Error('what arrived is not what was sent'); });
      if (plain.byteLength !== (last ? size - i * PIECE : PIECE)) throw new Error('what arrived is not what was sent');
      i++;
      got += plain.byteLength;
      held += plain.byteLength;
      parts.push(plain);
      if (held > FOLD) {
        parts = [new Blob(parts)];
        held = 0;
      }
      progress(got);
      if (last) {
        socket.send('done');
        resolve();
      }
    };
    key.catch(reject);
    socket.onmessage = (e) => { turn = turn.then(() => take(e.data)); turn.catch(reject); };
  });
  // Whatever it is, it is never shown as a page of this site.
  const done = Promise.race([finished, work.then(() => finished)])
    .then(() => {
      if (i !== n) throw new Error('not all of it arrived');
      return new Blob(parts, { type: 'application/octet-stream' });
    }).finally(() => socket.close());
  return { done, stop: () => socket.close() };
}
