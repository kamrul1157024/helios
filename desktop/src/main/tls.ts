import tls from 'node:tls'

/**
 * The key exchange groups the main process offers, most preferred first.
 *
 * A remote daemon is reached through a tunnel, so its traffic crosses the
 * internet under TLS, and a recording of it can be kept until a quantum
 * computer can break the key exchange. X25519MLKEM768 is the hybrid that
 * Chromium, Go and Cloudflare already speak: it is no weaker than X25519 alone,
 * and it holds up against that later attack.
 *
 * Electron's Node runs on BoringSSL, which knows the group but leaves it out of
 * what it offers by default. Chromium turns it on for its own network stack;
 * nothing does for Node's, which is where every request to a daemon is made
 * (global fetch for REST and SSE, `ws` for terminals). The classical groups
 * stay in the list so a server without ML-KEM still completes the handshake.
 */
export const KEY_EXCHANGE_GROUPS = 'X25519MLKEM768:X25519:P-256:P-384'

/**
 * Makes every TLS connection the main process opens offer the hybrid first.
 *
 * The default is read each time a secure context is built, so this covers fetch
 * and `ws` alike as long as it runs before the first connection — and any agent
 * that names its own `ecdhCurve` opts out of it.
 */
export function preferPostQuantum(): void {
  tls.DEFAULT_ECDH_CURVE = KEY_EXCHANGE_GROUPS
}
