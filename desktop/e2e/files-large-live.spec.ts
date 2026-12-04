// Large files through the real app and a real daemon (spec 67): a multi-GB
// video plays and seeks past 2 GiB through helios-file:, and a multi-GB file
// downloads to disk byte for byte. The stub daemon in daemon.ts cannot prove
// either, because it never streams more than a fixture.
//
// Skipped unless HELIOS_LIVE_DESKTOP_KEY names a paired device key (see
// desktop-live.spec.ts) and HELIOS_LIVE_LARGE_VIDEO / HELIOS_LIVE_LARGE_FILE
// name files on that daemon's machine:
//
//   HELIOS_LIVE_DESKTOP_KEY=key.json HELIOS_LIVE_LARGE_VIDEO=/tmp/big.mp4 \
//   HELIOS_LIVE_LARGE_FILE=/tmp/big.bin npx playwright test e2e/files-large-live.spec.ts
import crypto from 'node:crypto'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'

import { _electron as electron, expect, test, type ElectronApplication, type Page } from '@playwright/test'

import { fileSchemeUrl } from '../src/shared/file-scheme.ts'

const KEY = process.env.HELIOS_LIVE_DESKTOP_KEY ?? ''
const VIDEO = process.env.HELIOS_LIVE_LARGE_VIDEO ?? ''
const FILE = process.env.HELIOS_LIVE_LARGE_FILE ?? ''
const HOST = 'live'

test.skip(!KEY, 'set HELIOS_LIVE_DESKTOP_KEY to run against a live daemon')
test.setTimeout(600_000)

async function launch(userData: string): Promise<{ app: ElectronApplication; window: Page }> {
  const key = JSON.parse(fs.readFileSync(KEY, 'utf8')) as { kid: string; seed: string; url: string }
  fs.writeFileSync(
    path.join(userData, 'hosts.json'),
    JSON.stringify([{ id: HOST, name: HOST, url: key.url, device_id: key.kid, local: false, secret: key.seed, encrypted: false }]),
  )
  const app = await electron.launch({
    args: ['.', `--user-data-dir=${userData}`],
    env: { ...process.env, HELIOS_RELEASES_URL: 'data:application/json,[]' },
  })
  const window = await app.firstWindow()
  await window.waitForLoadState('domcontentloaded')
  return { app, window }
}

/** Streamed, because a file this size does not fit in one Buffer. */
async function sha256(file: string): Promise<string> {
  const hash = crypto.createHash('sha256')
  for await (const chunk of fs.createReadStream(file)) hash.update(chunk as Buffer)
  return hash.digest('hex')
}

test('a multi-GB video plays and seeks past 2 GiB', async () => {
  test.skip(!VIDEO, 'set HELIOS_LIVE_LARGE_VIDEO')
  const userData = fs.mkdtempSync(path.join(os.tmpdir(), 'helios-large-'))
  const { app, window } = await launch(userData)
  try {
    const src = fileSchemeUrl({ hostId: HOST, path: VIDEO })
    const result = await window.evaluate(async (url) => {
      const video = document.createElement('video')
      video.muted = true
      document.body.appendChild(video)
      const once = (name: string): Promise<void> =>
        new Promise((resolve, reject) => {
          video.addEventListener(name, () => resolve(), { once: true })
          video.addEventListener('error', () => reject(new Error(`video error ${video.error?.code}`)), { once: true })
        })
      video.src = url
      await once('loadedmetadata')
      const duration = video.duration
      await video.play()
      // Most of the way in is far past 2 GiB in this file; only a ranged
      // fetch gets there without pulling everything before it.
      video.currentTime = duration * 0.95
      await once('seeked')
      const at = video.currentTime
      await new Promise((r) => setTimeout(r, 1500))
      return { duration, at, after: video.currentTime, paused: video.paused }
    }, src)
    expect(result.duration).toBeGreaterThan(100)
    expect(result.at).toBeGreaterThan(result.duration * 0.9)
    expect(result.after).toBeGreaterThan(result.at)
    expect(result.paused).toBe(false)
  } finally {
    await app.close()
    fs.rmSync(userData, { recursive: true, force: true })
  }
})

test('a multi-GB file downloads byte for byte', async () => {
  test.skip(!FILE, 'set HELIOS_LIVE_LARGE_FILE')
  const userData = fs.mkdtempSync(path.join(os.tmpdir(), 'helios-large-'))
  const target = path.join(process.env.HELIOS_LIVE_DOWNLOAD_DIR ?? userData, 'downloaded.bin')
  const { app, window } = await launch(userData)
  try {
    // The save dialog is the one thing a test cannot click; answer it here.
    await app.evaluate(({ dialog }, file) => {
      dialog.showSaveDialog = (async () => ({ canceled: false, filePath: file })) as typeof dialog.showSaveDialog
    }, target)
    const saved = await window.evaluate(
      ({ host, file }) =>
        (window as unknown as { helios: { files: { download: (h: string, p: string) => Promise<unknown> } } }).helios.files.download(host, file),
      { host: HOST, file: FILE },
    )
    expect(saved).toMatchObject({ path: target, bytes: fs.statSync(FILE).size })
    expect(await sha256(target)).toBe(await sha256(FILE))
    expect(fs.readdirSync(path.dirname(target)).filter((n) => n.endsWith('.helios-part'))).toEqual([])
  } finally {
    await app.close()
    fs.rmSync(userData, { recursive: true, force: true })
  }
})
