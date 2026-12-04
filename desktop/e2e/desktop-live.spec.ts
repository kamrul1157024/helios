// The remote desktop against a real daemon, a real guacd and a real XFCE
// session (spec 66, "Live e2e"). Every other desktop spec talks to the stub in
// desktop-stub.ts, which proves the view and never the wire.
//
// Skipped unless HELIOS_LIVE_DESKTOP_KEY names a paired device key, which
// test/e2e-desktop/run.sh leaves at test/e2e-desktop/.out/key.json:
//
//   test/e2e-desktop/run.sh
//   HELIOS_LIVE_DESKTOP_KEY=../test/e2e-desktop/.out/key.json \
//     npx playwright test e2e/desktop-live.spec.ts
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'

import { _electron as electron, chromium, expect, test, type Page } from '@playwright/test'

import { signJWT } from '../src/main/keys.ts'

import { snap } from './screenshots.ts'

const KEY = process.env.HELIOS_LIVE_DESKTOP_KEY ?? ''

interface PairedKey {
  kid: string
  seed: string
  url: string
}

test.skip(!KEY, 'set HELIOS_LIVE_DESKTOP_KEY to run against a live daemon')
test.setTimeout(180_000)

/** How many distinct colours a sample grid of the remote screen holds. */
async function colours(window: Page, stage = '.desktop-stage'): Promise<number> {
  return window.evaluate((selector) => {
    const canvases = [...document.querySelectorAll<HTMLCanvasElement>(`${selector} canvas`)]
    const screen = canvases.sort((a, b) => b.width - a.width)[0]
    const ctx = screen?.getContext('2d')
    if (!screen || !ctx || screen.width < 64) return 0
    const seen = new Set<string>()
    for (let y = 8; y < screen.height; y += Math.floor(screen.height / 16)) {
      for (let x = 8; x < screen.width; x += Math.floor(screen.width / 16)) {
        const d = ctx.getImageData(x, y, 1, 1).data
        seen.add(`${d[0]},${d[1]},${d[2]}`)
      }
    }
    return seen.size
  }, stage)
}

function readKey(): PairedKey {
  return JSON.parse(fs.readFileSync(KEY, 'utf8')) as PairedKey
}

test('the real desktop draws XFCE and takes a click', async () => {
  const key = readKey()
  const userData = fs.mkdtempSync(path.join(os.tmpdir(), 'helios-live-'))
  fs.writeFileSync(
    path.join(userData, 'hosts.json'),
    JSON.stringify([
      { id: 'live', name: 'live', url: key.url, device_id: key.kid, local: false, secret: key.seed, encrypted: false },
    ]),
  )
  const app = await electron.launch({
    args: ['.', `--user-data-dir=${userData}`],
    env: { ...process.env, HELIOS_RELEASES_URL: 'data:application/json,[]' },
  })
  try {
    const window = await app.firstWindow()
    await window.locator('.host-meta button', { hasText: 'Desktop' }).click()
    await expect(window.locator('.desktop-view')).toBeVisible()
    // A host that lacks a part installs it here, the way a person would.
    const install = window.getByRole('button', { name: 'Install' })
    const viewport = window.locator('.desktop-viewport')
    await expect(install.or(viewport)).toBeVisible({ timeout: 30_000 })
    if (await install.isVisible()) await install.click()
    await expect(viewport).toHaveAttribute('data-link', 'connected', { timeout: 150_000 })

    // An XFCE desktop has a panel, icons and a wallpaper colour; a blank or
    // black canvas has one colour.
    await expect.poll(() => colours(window), { timeout: 60_000 }).toBeGreaterThan(3)
    await snap(window, 'desktop-live-ready')

    // A right click on the desktop opens XFCE's menu, which changes pixels.
    const before = await colours(window)
    const stage = window.locator('.desktop-stage canvas').first()
    const box = await stage.boundingBox()
    if (!box) throw new Error('no canvas')
    await window.mouse.click(box.x + box.width / 2, box.y + box.height / 2, { button: 'right' })
    await expect.poll(() => colours(window), { timeout: 20_000 }).not.toBe(before)
    await snap(window, 'desktop-live-menu')
    await window.keyboard.press('Escape')
  } finally {
    await app.close()
    fs.rmSync(userData, { recursive: true, force: true })
  }
})

test('the phone page draws the real desktop from a single-use ticket', async () => {
  const key = readKey()
  const auth = `Bearer ${signJWT({ kid: key.kid, seed: key.seed })}`
  const res = await fetch(`${key.url}/api/desktop/ticket`, { method: 'POST', headers: { Authorization: auth } })
  expect(res.status).toBe(200)
  const { ticket } = (await res.json()) as { ticket: string }

  const browser = await chromium.launch()
  try {
    const page = await browser.newPage({ viewport: { width: 412, height: 860 }, hasTouch: true, isMobile: true })
    const messages: string[] = []
    await page.exposeFunction('__heliosPost', (m: string) => messages.push(m))
    await page.addInitScript(() => {
      const w = window as unknown as { HeliosDesktop: { postMessage: (m: string) => void }; __heliosPost: (m: string) => void }
      w.HeliosDesktop = { postMessage: (m) => w.__heliosPost(m) }
    })
    await page.goto(`${key.url}/desktop/#ticket=${ticket}&width=1280&height=800&dpi=120`)
    await expect.poll(() => messages.some((m) => m.includes('"connected"')), { timeout: 60_000 }).toBe(true)
    await expect.poll(() => colours(page, 'body'), { timeout: 60_000 }).toBeGreaterThan(3)
    // The fragment held a ticket; it must not stay in the address.
    expect(page.url()).not.toContain('ticket')
    await page.screenshot({ path: path.join(__dirname, 'screenshots', 'desktop-live-phone.png') })
  } finally {
    await browser.close()
  }
})
