import { createWriteStream } from 'node:fs'
import { rename, rm } from 'node:fs/promises'
import path from 'node:path'
import { Readable, Transform } from 'node:stream'
import { pipeline } from 'node:stream/promises'
import type { ReadableStream as WebReadableStream } from 'node:stream/web'

import { protocol } from 'electron'

import type { ApiClient } from './api.ts'
import type { HostRegistry } from './hosts.ts'
import {
  FILE_SCHEME,
  forwardedRequestHeaders,
  forwardedResponseHeaders,
  parseFileSchemeUrl,
} from '../shared/file-scheme.ts'

/**
 * Answers `helios-file:` by streaming the host's raw read (spec 67, 2.2).
 *
 * The bearer header is added here, so the renderer never holds it. Range and
 * If-Range go through untouched and the daemon's 206 comes back as it is, so a
 * media element seeks without downloading what it skips. The body is handed
 * over as a stream, not read first.
 */
export function serveFiles(hosts: HostRegistry): void {
  protocol.handle(FILE_SCHEME, async (request) => {
    const target = parseFileSchemeUrl(request.url)
    const host = target ? hosts.get(target.hostId) : undefined
    if (!target || !host) return new Response('not found', { status: 404 })
    try {
      const upstream = await host.api.openRaw(target.path, {
        // Identity, so Content-Length and Content-Range describe the bytes the
        // element is handed.
        headers: { ...forwardedRequestHeaders(request.headers), 'Accept-Encoding': 'identity' },
        signal: request.signal,
      })
      return new Response(upstream.body, {
        status: upstream.status,
        headers: forwardedResponseHeaders(upstream.headers),
      })
    } catch (err) {
      return new Response(err instanceof Error ? err.message : String(err), { status: 502 })
    }
  })
}

export interface DownloadProgress {
  /** The file on the host, which is how the window tells downloads apart. */
  path: string
  received: number
  /** Zero when the daemon did not say. */
  total: number
}

/** At most this often a progress event goes to the window. */
const PROGRESS_INTERVAL = 100

/**
 * Streams one file to `destination` without holding it in memory.
 *
 * The bytes land in a temporary file beside the destination and are renamed
 * into place only once all of them have arrived, so a failed or cancelled
 * download never leaves a truncated file under the name the user chose.
 */
export async function downloadTo(
  api: ApiClient,
  source: string,
  destination: string,
  onProgress: (received: number, total: number) => void,
): Promise<number> {
  const response = await api.openRaw(source, { download: true })
  if (!response.ok || !response.body) throw await api.rawFailure(response)
  const total = Number(response.headers.get('X-Helios-Size')) || Number(response.headers.get('Content-Length')) || 0

  let received = 0
  let reported = 0
  const counter = new Transform({
    transform(chunk: Buffer, _encoding, done) {
      received += chunk.length
      const now = Date.now()
      if (now - reported >= PROGRESS_INTERVAL) {
        reported = now
        onProgress(received, total)
      }
      done(null, chunk)
    },
  })

  const partial = path.join(path.dirname(destination), `.${path.basename(destination)}.helios-part`)
  try {
    await pipeline(
      Readable.fromWeb(response.body as unknown as WebReadableStream<Uint8Array>),
      counter,
      createWriteStream(partial),
    )
    await rename(partial, destination)
  } catch (err) {
    await rm(partial, { force: true })
    throw err
  }
  onProgress(received, total)
  return received
}
