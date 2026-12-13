// The list of who is in a group. Whoever starts one makes a key for it and signs
// every list with that, so that nobody else can change who is in it or what it is
// called. The key is only in memory, and a group whose owner has gone stays as it
// is. internal/core/group.go checks the same things. See GROUPS.md.

const KEY = { name: 'ECDSA', namedCurve: 'P-256' };
const SIGNING = { name: 'ECDSA', hash: 'SHA-256' };

export const MOST = 8; // people, with yourself
export const LONGEST = 40; // characters of a name

const toText = (buffer) => btoa(String.fromCharCode(...new Uint8Array(buffer)))
  .replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
const toBytes = (text) => Uint8Array.from(atob(text.replace(/-/g, '+').replace(/_/g, '/')), (c) => c.charCodeAt(0));

// BREAKS is what would end a line or turn the text around it.
const BREAKS = /[\p{Cc}\u2028\u2029\u061c\u200e\u200f\u202a-\u202e\u2066-\u2069]/gu;

// cleanName is a name as it can be in a list.
export const cleanName = (s) => [...s.replace(BREAKS, ' ').replace(/\s+/g, ' ').trim()].slice(0, LONGEST).join('').trim();

const signed = (g) => new TextEncoder().encode(
  ['websip group', g.id, g.version, g.owner, g.members.join(','), g.name || ''].join('\n'));

export async function newKeys() {
  const pair = await crypto.subtle.generateKey(KEY, false, ['sign', 'verify']);
  const raw = await crypto.subtle.exportKey('raw', pair.publicKey);
  return { secret: pair.privateKey, pub: toText(raw), id: toText(await crypto.subtle.digest('SHA-256', raw)) };
}

// sign makes a list of a version, the owner, the members and maybe a name.
export async function sign(keys, { version, owner, members, name }) {
  const g = { id: keys.id, pub: keys.pub, version, owner, members, ...(name && { name }) };
  g.sig = toText(await crypto.subtle.sign(SIGNING, keys.secret, signed(g)));
  return g;
}

// genuine reports whether a list is whole and was signed by whoever has the key of
// this group.
export async function genuine(g) {
  const number = (n) => /^[1-9]\d{8}$/.test(n);
  if (!g || !Number.isSafeInteger(g.version) || g.version < 1 || !Array.isArray(g.members) || g.members.length > MOST ||
    !g.members.every(number) || new Set(g.members).size !== g.members.length || !g.members.includes(g.owner) ||
    g.name !== undefined && (typeof g.name !== 'string' || [...g.name].length > LONGEST || g.name.search(BREAKS) >= 0)) return false;
  try {
    const raw = toBytes(g.pub);
    if (toText(await crypto.subtle.digest('SHA-256', raw)) !== g.id) return false;
    const key = await crypto.subtle.importKey('raw', raw, KEY, false, ['verify']);
    return await crypto.subtle.verify(SIGNING, key, toBytes(g.sig), signed(g));
  } catch (e) {
    return false;
  }
}
