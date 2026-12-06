import { createHash, X509Certificate } from 'node:crypto'
import https from 'node:https'
import { isIP } from 'node:net'
import type { Duplex } from 'node:stream'
import tls from 'node:tls'

import { Agent, fetch as undiciFetch } from 'undici'

/**
 * Trust for a host on the LAN, which serves a certificate it made itself
 * (spec 68).
 *
 * No CA vouches for it, so the pairing QR carried the hash of its public key
 * instead, and that hash is the whole of the trust decision: a pinned host is
 * reached through a socket that is handed to the HTTP stack only after the
 * key it presented matches. Nothing is written to the socket before that, so
 * a host that fails the check never sees a request, let alone a bearer token.
 */

export type Fetch = typeof globalThis.fetch

const CONNECT_TIMEOUT = 10_000

/** `sha256/<base64>` of a certificate's SubjectPublicKeyInfo, as the daemon writes it. */
export function spkiPin(der: Buffer): string {
  const spki = new X509Certificate(der).publicKey.export({ type: 'spki', format: 'der' })
  return `sha256/${createHash('sha256').update(spki).digest('base64')}`
}

/** Why the socket's peer fails the pin, or undefined when it passes. */
export function pinFailure(socket: tls.TLSSocket, pin: string): Error | undefined {
  const cert = socket.getPeerCertificate()
  if (!cert?.raw) return new Error('the host presented no certificate')
  const got = spkiPin(cert.raw)
  return got === pin ? undefined : new Error(`the host's key (${got}) is not the one this app paired with`)
}

interface Target {
  host: string
  port: number
  servername?: string
}

/**
 * Opens a TLS socket and hands it over only once its key matches the pin.
 *
 * Chain and hostname checks are off on purpose: the certificate is
 * self-signed and names whatever address the machine had when it was made.
 */
export function connectPinned(target: Target, pin: string, done: (err: Error | null, socket?: tls.TLSSocket) => void): void {
  const servername = target.servername && !isIP(target.servername) ? target.servername : undefined
  const socket = tls.connect({
    host: target.host,
    port: target.port,
    servername,
    ALPNProtocols: ['http/1.1'],
    rejectUnauthorized: false,
  })
  let settled = false
  const settle = (err: Error | null): void => {
    if (settled) return
    settled = true
    clearTimeout(timer)
    socket.off('error', settle)
    if (err) {
      socket.destroy()
      done(err)
      return
    }
    done(null, socket)
  }
  const timer = setTimeout(() => settle(new Error(`TLS connect to ${target.host} timed out`)), CONNECT_TIMEOUT)
  socket.once('error', settle)
  socket.once('secureConnect', () => settle(pinFailure(socket, pin) ?? null))
}

/**
 * The fetch a host's requests go through. A host with no pin keeps the global
 * fetch and its normal CA and hostname checks.
 */
export function fetcherFor(pin?: string): Fetch {
  if (!pin) return (input, init) => fetch(input, init)
  const dispatcher = new Agent({
    connect: (opts, callback) => {
      connectPinned(
        { host: opts.hostname, port: Number(opts.port) || 443, servername: opts.servername ?? opts.hostname },
        pin,
        (err, socket) => (err || !socket ? callback(err ?? new Error('no socket'), null) : callback(null, socket)),
      )
    },
  })
  // undici's own fetch, not the global one: the global fetch is a different
  // undici build inside Node, and a dispatcher is only sure to fit its own.
  return (async (input: Parameters<Fetch>[0], init?: RequestInit) =>
    undiciFetch(input as never, { ...(await portableInit(init)), dispatcher } as never)) as unknown as Fetch
}

/**
 * The init with any global FormData encoded to bytes first. undici's own fetch
 * does not recognise the FormData class of the undici inside Node, and would
 * send it as the text "[object FormData]".
 */
async function portableInit(init?: RequestInit): Promise<RequestInit | undefined> {
  if (!(init?.body instanceof FormData)) return init
  const encoded = new Response(init.body)
  const headers = Object.fromEntries(new Headers(init.headers))
  headers['content-type'] = encoded.headers.get('content-type') ?? 'multipart/form-data'
  return { ...init, headers, body: new Uint8Array(await encoded.arrayBuffer()) }
}

/** An https.Agent for `ws` that holds sockets to the same pin. */
class PinnedAgent extends https.Agent {
  private readonly pin: string

  constructor(pin: string) {
    super({ keepAlive: false })
    this.pin = pin
  }

  override createConnection(
    options: { host?: string | null; hostname?: string | null; port?: number | string | null; servername?: string },
    callback?: (err: Error | null, stream: Duplex) => void,
  ): Duplex | null | undefined {
    const host = options.hostname ?? options.host ?? 'localhost'
    connectPinned(
      { host, port: Number(options.port) || 443, servername: options.servername ?? host },
      this.pin,
      (err, socket) => callback?.(err, socket as Duplex),
    )
    return undefined
  }
}

/** The agent a host's WebSockets use, or undefined for normal TLS checks. */
export function wsAgentFor(pin?: string): https.Agent | undefined {
  return pin ? new PinnedAgent(pin) : undefined
}
