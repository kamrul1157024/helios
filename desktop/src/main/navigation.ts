import { shell, type WebContents } from 'electron'

import { isWebURL } from './external-url.ts'

/**
 * Keeps a window on the page it loaded.
 *
 * Nothing in this app should navigate. Links open in the user's browser, and an
 * attempt to navigate the window itself is a bug or worse. Without an open
 * handler Electron gives a popup a window of its own, with the opener's
 * preload, so a link in agent-supplied content would load a remote page with
 * the full `window.helios` bridge.
 */
export function lockNavigation(contents: WebContents): void {
  // Web links open in the browser; anything else (file:, javascript:, …) is
  // dropped. The renderer's terminal link handlers route here via window.open.
  contents.setWindowOpenHandler(({ url }) => {
    if (isWebURL(url)) void shell.openExternal(url)
    return { action: 'deny' }
  })
  contents.on('will-navigate', (event, url) => {
    if (url !== contents.getURL()) event.preventDefault()
  })
}
