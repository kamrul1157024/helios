/**
 * The `helios://pair?url=…&token=…[&pin=…]` link the setup QR encodes.
 *
 * Apart from hosts.ts so it can be tested without Electron.
 */

/** The pin's shape: `sha256/` and the base64 of 32 bytes. */
const PIN_PATTERN = /^sha256\/[A-Za-z0-9+/]{43}=$/

export function parsePairingURL(input: string): { url: string; token: string; pin?: string } {
  const trimmed = input.trim()
  // Accept the scheme form and a bare query, since people paste both.
  const query = trimmed.includes('?') ? trimmed.slice(trimmed.indexOf('?') + 1) : trimmed
  const params = new URLSearchParams(query)
  const url = params.get('url')
  const token = params.get('token')
  if (!url || !token) throw new Error('pairing link needs both url and token')
  const pin = params.get('pin') ?? undefined
  if (pin !== undefined) {
    if (!PIN_PATTERN.test(pin)) throw new Error('pairing link has a malformed pin')
    if (!url.startsWith('https://')) throw new Error('pairing link pins a key but its URL is not https')
  }
  return { url: url.replace(/\/$/, ''), token, ...(pin ? { pin } : {}) }
}
