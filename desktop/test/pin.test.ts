// A LAN host serves a certificate it made itself, and the app trusts the hash
// of its key instead of a CA (spec 68). These run real TLS servers on loopback
// with throwaway self-signed certificates, so what is proved is what the
// sockets do, not what a mock says.
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { createHash, X509Certificate } from 'node:crypto'
import { mkdtempSync, readFileSync, rmSync } from 'node:fs'
import https from 'node:https'
import type { AddressInfo } from 'node:net'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { after, before, test } from 'node:test'

import { WebSocket, WebSocketServer } from 'ws'

import { parsePairingURL } from '../src/main/pairing-link.ts'
import { fetcherFor, spkiPin, wsAgentFor } from '../src/main/pin.ts'

interface Identity {
  key: Buffer
  cert: Buffer
  pin: string
}

const dir = mkdtempSync(join(tmpdir(), 'helios-pin-'))

function selfSigned(name: string): Identity {
  const key = join(dir, `${name}.key`)
  const cert = join(dir, `${name}.crt`)
  execFileSync('openssl', [
    'req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256', '-nodes',
    '-keyout', key, '-out', cert, '-days', '1', '-subj', '/CN=helios',
    '-addext', 'subjectAltName=IP:127.0.0.1',
  ], { stdio: 'ignore' })
  const pem = readFileSync(cert)
  return { key: readFileSync(key), cert: pem, pin: spkiPin(new X509Certificate(pem).raw) }
}

let host: Identity
let stranger: Identity
let server: https.Server
let base: string
let requests = 0
let lastBody = ''
let lastType = ''

before(async () => {
  host = selfSigned('host')
  stranger = selfSigned('stranger')
  server = https.createServer({ key: host.key, cert: host.cert }, (req, res) => {
    requests++
    const chunks: Buffer[] = []
    req.on('data', (chunk: Buffer) => chunks.push(chunk))
    req.on('end', () => {
      lastBody = Buffer.concat(chunks).toString()
      lastType = req.headers['content-type'] ?? ''
      res.end('ok')
    })
  })
  const wss = new WebSocketServer({ server })
  wss.on('connection', (socket) => socket.send('hello'))
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve))
  base = `https://127.0.0.1:${(server.address() as AddressInfo).port}`
})

after(() => {
  server.closeAllConnections()
  server.close()
  rmSync(dir, { recursive: true, force: true })
})

test('the pin is the SHA-256 of the SubjectPublicKeyInfo, as openssl computes it', () => {
  const spki = execFileSync('openssl', ['pkey', '-pubin', '-outform', 'der'], {
    input: execFileSync('openssl', ['x509', '-pubkey', '-noout'], { input: host.cert }),
  })
  assert.equal(host.pin, `sha256/${createHash('sha256').update(spki).digest('base64')}`)
})

test('a pinned fetch reaches the host whose key matches', async () => {
  const res = await fetcherFor(host.pin)(`${base}/api/health`)
  assert.equal(res.status, 200)
  assert.equal(await res.text(), 'ok')
})

// Uploads build a global FormData and hand it to the pinned fetch, which is
// undici's own build rather than Node's.
test('a pinned fetch sends a multipart form built from the global FormData', async () => {
  const form = new FormData()
  form.append('file', new Blob(['payload'], { type: 'text/plain' }), 'a.txt')
  const res = await fetcherFor(host.pin)(`${base}/api/upload`, { method: 'POST', body: form })
  assert.equal(res.status, 200)
  assert.match(lastType, /^multipart\/form-data; boundary=/)
  assert.match(lastBody, /filename="a\.txt"[\s\S]*payload/)
})

test('a pinned fetch honours an abort signal', async () => {
  await assert.rejects(fetcherFor(host.pin)(`${base}/api/events`, { signal: AbortSignal.abort() }), { name: 'AbortError' })
})

test('a pinned fetch refuses another self-signed key before sending anything', async () => {
  const before = requests
  await assert.rejects(fetcherFor(stranger.pin)(`${base}/api/health`, { headers: { Authorization: 'Bearer secret' } }))
  assert.equal(requests, before, 'the request reached a host with the wrong key')
})

test('an unpinned host still gets the normal CA check', async () => {
  await assert.rejects(fetcherFor(undefined)(`${base}/api/health`))
})

test('a pinned WebSocket opens to the matching key', async () => {
  const ws = new WebSocket(`${base.replace(/^https/, 'wss')}/`, { agent: wsAgentFor(host.pin) })
  const first = await new Promise<string>((resolve, reject) => {
    ws.once('message', (data) => resolve(data.toString()))
    ws.once('error', reject)
  })
  ws.close()
  assert.equal(first, 'hello')
})

test('a pinned WebSocket refuses another key', async () => {
  const ws = new WebSocket(`${base.replace(/^https/, 'wss')}/`, { agent: wsAgentFor(stranger.pin) })
  await assert.rejects(
    new Promise((resolve, reject) => {
      ws.once('open', resolve)
      ws.once('error', reject)
    }),
  )
})

test('no pin means no pinned WebSocket agent', () => {
  assert.equal(wsAgentFor(undefined), undefined)
})

test('the pairing link carries the pin when the daemon sent one', () => {
  const pin = host.pin
  const link = `helios://pair?url=https://192.168.1.20:7655&token=tok&pin=${encodeURIComponent(pin)}`
  assert.deepEqual(parsePairingURL(link), { url: 'https://192.168.1.20:7655', token: 'tok', pin })
  assert.deepEqual(parsePairingURL('helios://pair?url=https://x.example/&token=tok'), {
    url: 'https://x.example',
    token: 'tok',
  })
})

test('a pairing link with a broken pin, or a pin on plain HTTP, is refused', () => {
  assert.throws(() => parsePairingURL('helios://pair?url=https://10.0.0.2:7655&token=t&pin=sha256%2Fshort'))
  const pin = encodeURIComponent(host.pin)
  assert.throws(() => parsePairingURL(`helios://pair?url=http://10.0.0.2:7655&token=t&pin=${pin}`))
})
