// Pictures, video and downloads in the files panel (spec 67).
//
// The video is a real four-second VP9 file, made with ffmpeg and committed, and
// the stub daemon answers its Range requests the way http.ServeContent does. So
// what is tested is the whole path: the element asks `helios-file:`, the main
// process adds the key and forwards the range, and the 206 comes back.
import fs from 'node:fs/promises'
import os from 'node:os'
import path from 'node:path'

import type { ElectronApplication, Locator, Page } from '@playwright/test'

import { REPO, rangesAsked, rawQueries, seedBinary } from './daemon.ts'
import { expect, test } from './fixtures.ts'

const ALPHA = 'Alpha'
const MEDIA = path.join(__dirname, 'media')
const CLIP = `${REPO}/clip.webm`
const PIXEL = `${REPO}/pixel.png`
const POSTER = `${REPO}/poster.png`

function shown(window: Page): Locator {
  return window.locator('.panel-keep:not([hidden])')
}

/**
 * Seeds the files and opens the panel. Seeded in the test body rather than a
 * hook: the daemon fixture resets the files when it starts, and a hook that
 * asks for no fixture runs before it.
 */
async function openFiles(window: Page): Promise<void> {
  seedBinary(CLIP, await fs.readFile(path.join(MEDIA, 'clip.webm')), 'video/webm')
  seedBinary(PIXEL, await fs.readFile(path.join(MEDIA, 'pixel.png')), 'image/png')
  seedBinary(POSTER, await fs.readFile(path.join(MEDIA, 'pixel.png')), 'image/png', true)
  await window.locator('.session-row', { hasText: ALPHA }).click()
  await window.locator('.panel-tabs button', { hasText: 'files' }).first().click()
}

/** Answers the next save dialog with `target`, as a person picking it would. */
async function answerSaveDialog(app: ElectronApplication, target: string): Promise<void> {
  await app.evaluate(({ dialog }, filePath) => {
    dialog.showSaveDialog = (async () => ({ canceled: false, filePath })) as typeof dialog.showSaveDialog
  }, target)
}


test('a picture opens and says its size', async ({ window }) => {
  await openFiles(window)
  await shown(window).locator('.tree-row', { hasText: 'pixel.png' }).click()
  await expect(shown(window).locator('.ws-image img')).toBeVisible()
  await expect(shown(window).locator('.ws-file-head .pill', { hasText: '32 × 24' })).toBeVisible()
})

test('a picture too big for the cache streams instead', async ({ window }) => {
  await openFiles(window)
  await shown(window).locator('.tree-row', { hasText: 'poster.png' }).click()
  await expect(shown(window).locator('.ws-file-head .pill', { hasText: '32 × 24' })).toBeVisible()
  const asked = rawQueries().filter((query) => query.get('path') === POSTER)
  expect(asked.some((query) => query.get('stream') === '1')).toBe(true)
})

test('a video plays, and seeks by range', async ({ window }) => {
  await openFiles(window)
  await shown(window).locator('.tree-row', { hasText: 'clip.webm' }).click()
  const video = shown(window).locator('.ws-media video')
  await expect(video).toBeVisible()

  // Metadata first: the element knows how long the clip is without having
  // fetched all of it.
  await expect.poll(() => video.evaluate((el: HTMLVideoElement) => el.duration), { timeout: 15_000 }).toBeCloseTo(4, 0)

  const seekedTo = await video.evaluate(
    (el: HTMLVideoElement) =>
      new Promise<number>((resolve) => {
        el.addEventListener('seeked', () => resolve(el.currentTime), { once: true })
        el.currentTime = 2.5
      }),
  )
  expect(seekedTo).toBeCloseTo(2.5, 1)

  // Playing moves the clock on from where the seek left it.
  await video.evaluate((el: HTMLVideoElement) => {
    el.muted = true
    return el.play()
  })
  await expect.poll(() => video.evaluate((el: HTMLVideoElement) => el.currentTime)).toBeGreaterThan(2.7)

  // The element asked for ranges, through the scheme, and the main process
  // told the daemon it reads a stream.
  expect(rangesAsked().length).toBeGreaterThan(0)
  expect(rawQueries().every((query) => query.get('stream') === '1')).toBe(true)
})

test('a file downloads from the tree and from the header', async ({ app, window }) => {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'helios-download-'))
  try {
    await openFiles(window)

    const fromTree = path.join(dir, 'from-tree.webm')
    await answerSaveDialog(app, fromTree)
    await shown(window).locator('.tree-row', { hasText: 'clip.webm' }).click({ button: 'right' })
    await window.locator('.line-menu button', { hasText: 'Download…' }).click()
    await expect.poll(() => fs.readFile(fromTree).then((b) => b.length, () => 0)).toBeGreaterThan(0)
    expect((await fs.readFile(fromTree)).equals(await fs.readFile(path.join(MEDIA, 'clip.webm')))).toBe(true)
    await expect(window.locator('.toast', { hasText: 'Saved clip.webm' })).toBeVisible()

    const fromHeader = path.join(dir, 'from-header.png')
    await answerSaveDialog(app, fromHeader)
    await shown(window).locator('.tree-row', { hasText: 'pixel.png' }).click()
    await shown(window).locator('.ws-file-head button[aria-label="Download"]').click()
    await expect.poll(() => fs.readFile(fromHeader).then((b) => b.length, () => 0)).toBeGreaterThan(0)
    expect((await fs.readFile(fromHeader)).equals(await fs.readFile(path.join(MEDIA, 'pixel.png')))).toBe(true)

    expect(rawQueries().filter((query) => query.get('download') === '1')).toHaveLength(2)
    // Nothing half-written is left beside what was saved.
    expect((await fs.readdir(dir)).sort()).toEqual(['from-header.png', 'from-tree.webm'])
  } finally {
    await fs.rm(dir, { recursive: true, force: true })
  }
})
