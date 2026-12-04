// The scheme a <video>, <audio> or <img> in the renderer streams a host's file
// through (spec 67, 2.2).
//
// The renderer has no network and must never hold the device key, so it cannot
// make an authenticated request itself. The main process answers this scheme by
// calling `/api/file/raw` with the bearer header, and hands the body back as it
// arrives. Free of Electron, so both sides and the tests can share it.

export const FILE_SCHEME = 'helios-file'

export interface FileTarget {
  hostId: string
  path: string
}

/**
 * The URL for one file. `nonce` makes a new URL for the same file, which is
 * how Reload gets the element to fetch again rather than reuse what it holds.
 */
export function fileSchemeUrl(target: FileTarget, nonce?: number): string {
  const query = new URLSearchParams({ host: target.hostId, path: target.path })
  if (nonce) query.set('n', String(nonce))
  return `${FILE_SCHEME}://raw/?${query.toString()}`
}

/** The host and path a scheme URL names, or null when it names neither. */
export function parseFileSchemeUrl(url: string): FileTarget | null {
  let parsed: URL
  try {
    parsed = new URL(url)
  } catch {
    return null
  }
  if (parsed.protocol !== `${FILE_SCHEME}:` || parsed.hostname !== 'raw') return null
  const hostId = parsed.searchParams.get('host') ?? ''
  const path = parsed.searchParams.get('path') ?? ''
  if (!hostId || !path.startsWith('/')) return null
  return { hostId, path }
}

/** What a media element sends that the daemon has to see. Nothing else goes. */
const REQUEST_HEADERS = ['range', 'if-range']

/**
 * What a media element needs to hear back. The daemon's own validators and
 * policy stay behind: the element has no use for them, and the window's
 * policy is the one that governs the page.
 */
const RESPONSE_HEADERS = ['content-type', 'content-length', 'content-range', 'accept-ranges', 'last-modified']

function pick(from: Headers, names: string[]): Record<string, string> {
  const out: Record<string, string> = {}
  for (const name of names) {
    const value = from.get(name)
    if (value !== null) out[name] = value
  }
  return out
}

export function forwardedRequestHeaders(from: Headers): Record<string, string> {
  return pick(from, REQUEST_HEADERS)
}

export function forwardedResponseHeaders(from: Headers): Record<string, string> {
  return pick(from, RESPONSE_HEADERS)
}
