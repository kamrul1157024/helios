// A real daemon in local network mode, serving HTTPS with a certificate it
// made itself, and the real app reaching it through the pinned key (spec 68).
//
// The daemon is built from this checkout and runs with its own HOME and free
// ports, so it never meets the daemon a developer has running. Skipped where
// there is no Go toolchain to build it with.
import { execFileSync, spawn, type ChildProcess } from 'node:child_process'
import fs from 'node:fs'
import net from 'node:net'
import os from 'node:os'
import path from 'node:path'

import { _electron as electron, expect, test } from '@playwright/test'

import { generateDeviceKey, publicKeyBase64 } from '../src/main/keys.ts'
import { fetcherFor } from '../src/main/pin.ts'

const REPO = path.resolve(__dirname, '..', '..')

function hasGo(): boolean {
  try {
    execFileSync('go', ['version'], { stdio: 'ignore' })
    return true
  } catch {
    return false
  }
}

test.skip(!hasGo(), 'needs Go to build the daemon')
test.setTimeout(180_000)

function freePort(): Promise<number> {
  return new Promise((resolve, reject) => {
    const server = net.createServer()
    server.once('error', reject)
    server.listen(0, '127.0.0.1', () => {
      const { port } = server.address() as net.AddressInfo
      server.close(() => resolve(port))
    })
  })
}

interface Daemon {
  proc: ChildProcess
  home: string
  internal: number
}

async function startDaemon(): Promise<Daemon> {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 'helios-lan-'))
  const bin = path.join(home, 'helios')
  execFileSync('go', ['build', '-o', bin, './cmd/helios'], { cwd: REPO, stdio: 'inherit' })
  const internal = await freePort()
  const pub = await freePort()
  fs.mkdirSync(path.join(home, '.helios'), { recursive: true, mode: 0o700 })
  fs.writeFileSync(
    path.join(home, '.helios', 'config.yaml'),
    `server:\n  bind: localhost\n  internal_port: ${internal}\n  public_port: ${pub}\ntunnel:\n  provider: local\n`,
  )
  const env: NodeJS.ProcessEnv = { ...process.env, HOME: home }
  for (const name of Object.keys(env)) if (name.startsWith('HELIOS_')) delete env[name]
  const proc = spawn(bin, ['daemon', 'start'], { env, stdio: 'ignore' })
  return { proc, home, internal }
}

async function tunnel(daemon: Daemon): Promise<{ url: string; pin: string }> {
  const deadline = Date.now() + 30_000
  while (Date.now() < deadline) {
    try {
      const res = await fetch(`http://127.0.0.1:${daemon.internal}/internal/tunnel/status`)
      const status = (await res.json()) as { public_url?: string; tls_pin?: string }
      if (status.public_url && status.tls_pin) return { url: status.public_url, pin: status.tls_pin }
    } catch {
      // Not listening yet.
    }
    await new Promise((r) => setTimeout(r, 250))
  }
  throw new Error('the local tunnel never published a URL')
}

async function postJSON(url: string, body: unknown, send = fetch): Promise<Record<string, unknown>> {
  const res = await send(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) })
  if (!res.ok) throw new Error(`${url} returned ${res.status}`)
  return (await res.json()) as Record<string, unknown>
}

test('the app reaches a local-mode daemon over pinned HTTPS, and not an impostor key', async () => {
  const daemon = await startDaemon()
  const userData = fs.mkdtempSync(path.join(os.tmpdir(), 'helios-lan-app-'))
  try {
    const { url, pin } = await tunnel(daemon)
    expect(url).toMatch(/^https:\/\//)

    // Pair the way the app does, through the pin, then approve from loopback.
    const internal = `http://127.0.0.1:${daemon.internal}`
    const { token } = (await postJSON(`${internal}/internal/device/create`, {})) as { token: string }
    const key = generateDeviceKey()
    await postJSON(`${url}/api/auth/pair`, { token, kid: key.kid, public_key: publicKeyBase64(key.seed) }, fetcherFor(pin))
    await postJSON(`${internal}/internal/device/activate`, { kid: key.kid })

    const impostorPin = `sha256/${Buffer.alloc(32, 7).toString('base64')}`
    fs.writeFileSync(
      path.join(userData, 'hosts.json'),
      JSON.stringify([
        { id: 'lan', name: 'lan', url, device_id: key.kid, local: false, pin, secret: key.seed },
        { id: 'impostor', name: 'impostor', url, device_id: key.kid, local: false, pin: impostorPin, secret: key.seed },
      ]),
    )

    const app = await electron.launch({
      args: ['.', `--user-data-dir=${userData}`],
      env: { ...process.env, HELIOS_RELEASES_URL: 'data:application/json,[]' },
    })
    try {
      const window = await app.firstWindow()
      await window.waitForLoadState('domcontentloaded')
      await window.locator('.rail-item[aria-label="Settings"]').click()
      await window.locator('.settings-nav button', { hasText: 'Hosts' }).click()

      // Rows keep hosts.json's order; the names are in inputs, not text.
      const lan = window.locator('.host-row').nth(0)
      const impostor = window.locator('.host-row').nth(1)
      await expect(lan.locator('.dot')).toHaveClass(/online/, { timeout: 30_000 })
      // The version arrives over the pinned health call.
      await expect(lan).toContainText(' · v')
      await expect(impostor.locator('.dot')).toHaveClass(/offline/, { timeout: 30_000 })
      await expect(impostor).not.toContainText(' · v')
    } finally {
      await app.close()
    }
  } finally {
    daemon.proc.kill('SIGTERM')
    fs.rmSync(userData, { recursive: true, force: true })
    fs.rmSync(daemon.home, { recursive: true, force: true })
  }
})
