// The main process offers the post-quantum hybrid key exchange (see tls.ts).
//
// Every request to a daemon leaves from the main process — global fetch for
// REST and SSE, `ws` for terminals — through whatever tunnel fronts it. Against
// a server that accepts only X25519MLKEM768, a request that succeeds is one
// that offered it. Against one that accepts only X25519, a request that
// succeeds is the fallback that keeps a server without ML-KEM reachable.
//
// The servers are test/pq-tls, built with the Go toolchain. Their self-signed
// certificates are trusted through NODE_EXTRA_CA_CERTS, which changes trust and
// nothing else about how the app connects.
import { execFileSync, spawn, type ChildProcess } from 'node:child_process'
import { X509Certificate } from 'node:crypto'
import fs from 'node:fs/promises'
import os from 'node:os'
import path from 'node:path'
import readline from 'node:readline'

import { _electron as electron, expect, test, type ElectronApplication } from '@playwright/test'
import { WebSocket } from 'ws'

import { fetcherFor, spkiPin, wsAgentFor } from '../src/main/pin.ts'
import { preferPostQuantum } from '../src/main/tls.ts'

interface Server {
  url: string
  ca: string
  process: ChildProcess
}

interface Exchange {
  fetch: string
  ws: string
}

/** The suite runs from desktop/, one level below the Go module. */
const repo = path.resolve('..')

function hasGo(): boolean {
  try {
    execFileSync('go', ['version'], { stdio: 'ignore' })
    return true
  } catch {
    return false
  }
}

/** Starts a server and waits for the line that says where it is and what to trust. */
async function serve(binary: string, args: string[]): Promise<Server> {
  const child = spawn(binary, args, { stdio: ['ignore', 'pipe', 'inherit'] })
  const lines = readline.createInterface({ input: child.stdout! })
  const first = await lines[Symbol.asyncIterator]().next()
  lines.close()
  if (first.done) throw new Error(`pq-tls ${args.join(' ')} exited before it was ready`)
  const { url, ca } = JSON.parse(first.value) as { url: string; ca: string }
  return { url, ca, process: child }
}

test.describe('post-quantum TLS from the main process', () => {
  test.skip(!hasGo(), 'needs the Go toolchain to build test/pq-tls')

  let dir = ''
  let app: ElectronApplication | null = null
  let pq: Server | null = null
  let classical: Server | null = null

  test.beforeAll(async () => {
    test.setTimeout(180_000)
    dir = await fs.mkdtemp(path.join(os.tmpdir(), 'helios-pq-'))
    const binary = path.join(dir, 'pq-tls')
    execFileSync('go', ['build', '-o', binary, './test/pq-tls'], { cwd: repo, stdio: 'inherit' })
    pq = await serve(binary, [])
    classical = await serve(binary, ['-classical'])

    const caFile = path.join(dir, 'ca.pem')
    await fs.writeFile(caFile, pq.ca + classical.ca)
    const userData = path.join(dir, 'user-data')
    await fs.mkdir(userData)
    app = await electron.launch({
      args: ['.', `--user-data-dir=${userData}`],
      env: { ...process.env, HELIOS_RELEASES_URL: 'data:application/json,[]', NODE_EXTRA_CA_CERTS: caFile },
    })
  })

  test.afterAll(async () => {
    await app?.close()
    pq?.process.kill()
    classical?.process.kill()
    if (dir) await fs.rm(dir, { recursive: true, force: true })
  })

  /** One request each way from the main process; each answers with the group or the error. */
  async function exchange(url: string): Promise<Exchange> {
    return app!.evaluate(async ({ app: electronApp }, base) => {
      const reason = (err: unknown): string => {
        const e = err as { message?: string; code?: string; cause?: { code?: string; message?: string } }
        return `error: ${e.cause?.code ?? e.cause?.message ?? e.code ?? e.message}`
      }
      let fetched: string
      try {
        const res = await fetch(`${base}/`)
        fetched = ((await res.json()) as { curve: string }).curve
      } catch (err) {
        fetched = reason(err)
      }
      // The ws the app itself resolves: the main bundle leaves it external, so
      // it is required from beside that bundle.
      const { createRequire } = process.getBuiltinModule('node:module')
      const fromMain = createRequire(`${electronApp.getAppPath()}/dist/main/main.js`)
      const WebSocket = fromMain('ws') as typeof import('ws').WebSocket
      const ws = await new Promise<string>((resolve) => {
        const socket = new WebSocket(`${base.replace(/^https/, 'wss')}/ws`)
        socket.on('message', (data: Buffer) => {
          resolve(String(data))
          socket.close(1000)
        })
        socket.on('error', (err: Error) => resolve(reason(err)))
      })
      return { fetch: fetched, ws }
    }, url)
  }

  test('a server that accepts only X25519MLKEM768 is reached by fetch and ws', async () => {
    expect(await exchange(pq!.url)).toEqual({ fetch: 'X25519MLKEM768', ws: 'X25519MLKEM768' })
  })

  test('a server without ML-KEM is still reached, over X25519', async () => {
    expect(await exchange(classical!.url)).toEqual({ fetch: 'X25519', ws: 'X25519' })
  })

  // A LAN host is reached through sockets pin.ts opens itself (spec 68). They
  // name no ecdhCurve, so they inherit the default tls.ts sets, as every other
  // connection does. This runs pin.ts in the test's own Node with that default.
  test('a pinned host is reached over X25519MLKEM768 by fetch and ws', async () => {
    preferPostQuantum()
    const pin = spkiPin(new X509Certificate(pq!.ca).raw)
    const res = await fetcherFor(pin)(`${pq!.url}/`)
    const fetched = ((await res.json()) as { curve: string }).curve
    const ws = await new Promise<string>((resolve, reject) => {
      const socket = new WebSocket(`${pq!.url.replace(/^https/, 'wss')}/ws`, { agent: wsAgentFor(pin) })
      socket.on('message', (data: Buffer) => {
        resolve(String(data))
        socket.close(1000)
      })
      socket.on('error', reject)
    })
    expect({ fetch: fetched, ws }).toEqual({ fetch: 'X25519MLKEM768', ws: 'X25519MLKEM768' })
  })
})
