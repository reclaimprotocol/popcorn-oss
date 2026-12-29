import bcrypt from 'bcrypt';
import { createHmac, randomBytes } from 'node:crypto';

type Options = {
  compare?: (secret: string, hash: string) => Promise<boolean>;
  now?: () => number;
  ttlMs?: number;
  maxEntries?: number;
};

/**
 * Verifies client secrets, remembering successful checks for a short time.
 *
 * Keys are HMACs under a per-process random key, so no secret is retained. The stored hash is
 * part of the key, so a rotated secret never matches an older entry. Failures are not remembered.
 * Callers must still read the client on every request: this does not know if it is active.
 */
export function createSecretVerifier({
  compare = (secret, hash) => bcrypt.compare(secret, hash),
  now = () => performance.now(),
  ttlMs = 60_000,
  maxEntries = 1_000,
}: Options = {}) {
  const processKey = randomBytes(32);
  const verifiedUntil = new Map<string, number>();
  const inFlight = new Map<string, Promise<boolean>>();

  async function check(key: string, secret: string, hash: string): Promise<boolean> {
    try {
      const valid = await compare(secret, hash);
      if (valid) {
        // Re-insert, so the map stays ordered by expiry and the first entry is the oldest.
        verifiedUntil.delete(key);
        verifiedUntil.set(key, now() + ttlMs);
        if (verifiedUntil.size > maxEntries) verifiedUntil.delete(verifiedUntil.keys().next().value!);
      }
      return valid;
    } finally {
      inFlight.delete(key);
    }
  }

  return function verify(clientId: string, secret: string, hash: string): Promise<boolean> {
    const key = createHmac('sha256', processKey).update(JSON.stringify([clientId, hash, secret])).digest('base64');
    const expiresAt = verifiedUntil.get(key);
    if (expiresAt !== undefined) {
      if (now() < expiresAt) return Promise.resolve(true);
      verifiedUntil.delete(key);
    }
    // Simultaneous requests with the same credentials share one comparison.
    let pending = inFlight.get(key);
    if (!pending) {
      pending = check(key, secret, hash);
      inFlight.set(key, pending);
    }
    return pending;
  };
}
