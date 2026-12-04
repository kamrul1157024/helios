import assert from 'node:assert/strict'
import test from 'node:test'

import { iconKindOf, isMediaPath, kindOf, mimeForPath } from '../src/renderer/filetype.ts'
import {
  fileSchemeUrl,
  forwardedRequestHeaders,
  forwardedResponseHeaders,
  parseFileSchemeUrl,
} from '../src/shared/file-scheme.ts'

// See docs/specs/67-file-media-and-download.md.

test('video and audio are kinds of their own', () => {
  for (const path of ['/r/a.mp4', '/r/a.webm', '/r/a.MOV', '/r/a.mkv', '/r/a.m4v', '/r/a.ogv']) {
    assert.equal(kindOf(path), 'video', path)
    assert.ok(isMediaPath(path), path)
  }
  for (const path of ['/r/a.mp3', '/r/a.wav', '/r/a.ogg', '/r/a.m4a', '/r/a.flac', '/r/a.opus']) {
    assert.equal(kindOf(path), 'audio', path)
  }
  assert.equal(kindOf('/r/a.png'), 'image')
  assert.equal(kindOf('/r/a.ts'), 'text')
  assert.ok(!isMediaPath('/r/a.png'))
})

test('media gets the type the daemon serves it as, and a media icon', () => {
  assert.equal(mimeForPath('/r/a.mp4'), 'video/mp4')
  assert.equal(mimeForPath('/r/a.webm'), 'video/webm')
  assert.equal(mimeForPath('/r/a.mkv'), 'video/x-matroska')
  assert.equal(mimeForPath('/r/a.mp3'), 'audio/mpeg')
  assert.equal(mimeForPath('/r/a.m4a'), 'audio/mp4')
  assert.equal(iconKindOf('/r/clip.webm'), 'media')
  assert.equal(iconKindOf('/r/song.mp3'), 'media')
})

test('a scheme URL round-trips any path, spaces and unicode included', () => {
  for (const path of ['/repo/a.mp4', '/repo/with space/日本 #1?.webm', '/repo/a&b=c.mp3']) {
    const url = fileSchemeUrl({ hostId: 'host-1', path })
    assert.ok(url.startsWith('helios-file://raw/?'))
    assert.deepEqual(parseFileSchemeUrl(url), { hostId: 'host-1', path })
  }
})

test('a nonce makes a new URL for the same file', () => {
  const target = { hostId: 'h', path: '/a.mp4' }
  assert.notEqual(fileSchemeUrl(target, 1), fileSchemeUrl(target, 2))
  assert.deepEqual(parseFileSchemeUrl(fileSchemeUrl(target, 7)), target)
})

test('a scheme URL that names no host or no absolute path is refused', () => {
  assert.equal(parseFileSchemeUrl('helios-file://raw/?path=/a.mp4'), null)
  assert.equal(parseFileSchemeUrl('helios-file://raw/?host=h&path=a.mp4'), null)
  assert.equal(parseFileSchemeUrl('helios-file://other/?host=h&path=/a.mp4'), null)
  assert.equal(parseFileSchemeUrl('https://raw/?host=h&path=/a.mp4'), null)
  assert.equal(parseFileSchemeUrl('not a url'), null)
})

test('only the range headers go to the daemon', () => {
  const sent = forwardedRequestHeaders(
    new Headers({ Range: 'bytes=0-', 'If-Range': 'Wed, 21 Oct 2026 07:28:00 GMT', Cookie: 'x', Authorization: 'y' }),
  )
  assert.deepEqual(sent, { range: 'bytes=0-', 'if-range': 'Wed, 21 Oct 2026 07:28:00 GMT' })
})

test('only what a media element needs comes back', () => {
  const back = forwardedResponseHeaders(
    new Headers({
      'Content-Type': 'video/mp4',
      'Content-Length': '4',
      'Content-Range': 'bytes 0-3/10',
      'Accept-Ranges': 'bytes',
      'Content-Security-Policy': 'sandbox',
      ETag: 'W/"1-2"',
    }),
  )
  assert.deepEqual(back, {
    'content-type': 'video/mp4',
    'content-length': '4',
    'content-range': 'bytes 0-3/10',
    'accept-ranges': 'bytes',
  })
})
