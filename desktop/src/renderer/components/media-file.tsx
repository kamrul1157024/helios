import { useState } from 'react'

import { bridge } from '../bridge.ts'
import { fileSchemeUrl } from '../../shared/file-scheme.ts'
import { store } from '../store.ts'
import { Download, Reload } from './icons.tsx'
import { PathLabel } from './path-label.tsx'
import { baseName } from './tab-strip.ts'

/**
 * Asks where, and saves the host's file there (spec 67, 2.4).
 *
 * The main process streams it to disk; this only says how far it has got.
 * The progress line shares the toast, so a download in the background is
 * one quiet line rather than a dialog in the way.
 */
export async function downloadFile(hostId: string, path: string): Promise<void> {
  const name = baseName(path)
  const off = bridge.files.onDownloadProgress((progress) => {
    if (progress.path !== path || progress.total <= 0) return
    store.notify(`Downloading ${name} — ${Math.floor((progress.received / progress.total) * 100)}%`)
  })
  try {
    const saved = await bridge.files.download(hostId, path)
    if (saved) store.notify(`Saved ${name} to ${saved.path}`)
  } catch (err) {
    store.fail(err)
  } finally {
    off()
  }
}

/** The header button every file view carries. */
export function DownloadButton({ hostId, path }: { hostId: string; path: string }): JSX.Element {
  return (
    <button
      className="icon-btn tiny head-btn"
      title="Download"
      aria-label="Download"
      onClick={() => void downloadFile(hostId, path)}
    >
      <Download />
    </button>
  )
}

/**
 * A video, a sound, or a picture too big for the cache, streamed straight
 * from the host through `helios-file:` (spec 67, 2.3).
 *
 * Nothing here reads the file. The element asks for the ranges it needs as it
 * plays and seeks, and the main process adds the key on the way out.
 */
export function MediaFile({
  hostId,
  path,
  label,
  kind,
}: {
  hostId: string
  path: string
  /** The path as the panel shows it, relative to the root. */
  label: string
  kind: 'video' | 'audio' | 'image'
}): JSX.Element {
  // A new URL for the same file is what makes the element fetch it again.
  const [nonce, setNonce] = useState(0)
  const [failed, setFailed] = useState(false)
  const [size, setSize] = useState<{ width: number; height: number } | null>(null)
  const src = fileSchemeUrl({ hostId, path }, nonce)
  const reload = (): void => {
    setFailed(false)
    setNonce(Date.now())
  }

  return (
    <div className="ws-editor">
      <header className="ws-file-head">
        <PathLabel path={label} className="preview-path" />
        {size && <span className="pill">{`${size.width} × ${size.height}`}</span>}
        <span className="grow" />
        <button className="icon-btn tiny head-btn" title="Reload from disk" aria-label="Reload from disk" onClick={reload}>
          <Reload />
        </button>
        <DownloadButton hostId={hostId} path={path} />
      </header>
      {failed ? (
        <div className="ws-error" role="alert">
          <p>This file cannot be played here. Download it to open it in another app.</p>
          <button className="tiny" onClick={reload}>
            Retry
          </button>
        </div>
      ) : (
        <div className={kind === 'image' ? 'ws-image' : 'ws-media'}>
          {kind === 'video' && (
            <video key={src} src={src} controls preload="metadata" onError={() => setFailed(true)} />
          )}
          {kind === 'audio' && (
            <audio key={src} src={src} controls preload="metadata" onError={() => setFailed(true)} />
          )}
          {kind === 'image' && (
            <img
              src={src}
              alt={baseName(path)}
              onLoad={(event) =>
                setSize({ width: event.currentTarget.naturalWidth, height: event.currentTarget.naturalHeight })
              }
              onError={() => setFailed(true)}
            />
          )}
        </div>
      )}
    </div>
  )
}
