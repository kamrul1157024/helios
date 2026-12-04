import path from 'node:path'

import { app, BrowserWindow, clipboard, dialog, ipcMain, shell, type IpcMainInvokeEvent } from 'electron'

import { type ApiClient } from './api.ts'
import type { DesktopManager, OpenDesktopRequest } from './desktop.ts'
import { downloadTo, type DownloadProgress } from './files.ts'
import { stagePreview } from './main.ts'
import type { HostRegistry } from './hosts.ts'
import type { Notifier } from './notify.ts'
import type { PrefsStore } from './prefs.ts'
import type { TerminalManager } from './terminals.ts'
import type { ThemeRegistry } from './themes.ts'
import type { UpdateChecker } from './updates.ts'
import type { SegmentId } from '../shared/status-line.ts'
import { DEFAULT_INTENSITY } from '../shared/theme/backdrop.ts'
import type { BackdropSpec } from '../shared/theme/vscode.ts'
import type { AppearancePrefs, BackdropState, Density } from '../shared/models.ts'

/**
 * REST calls the renderer may make. An allow-list rather than a reflective
 * bridge: the renderer is trusted code, but a typo should fail here rather than
 * reach for something on ApiClient that was never meant to be remote — and the
 * list doubles as the contract between the two processes.
 */
const API_METHODS = new Set<keyof ApiClient>([
  'listSessions',
  'getSession',
  'listDirectories',
  'transcript',
  'transcriptSince',
  'subagents',
  'sendPrompt',
  'touchSession',
  'setSessionOrder',
  'listChannels',
  'createChannel',
  'channelMessages',
  'channelThread',
  'postToChannel',
  'addToChannel',
  'renameChannel',
  'setChannelArchived',
  'deleteChannel',
  'listSchedules',
  'createSchedule',
  'updateSchedule',
  'deleteSchedule',
  'runSchedule',
  'checkSchedule',
  'scheduleLog',
  'listGroups',
  'createGroup',
  'renameGroup',
  'deleteGroup',
  'setGroupOrder',
  'setSessionGroup',
  'moveGroup',
  'uploadFiles',
  'stop',
  'terminate',
  'resume',
  'forkSession',
  'wake',
  'openShell',
  'terminals',
  'killTerminal',
  'setPermissionMode',
  'generateTitle',
  'patchSession',
  'deleteSession',
  'createSession',
  'notifications',
  'notificationAction',
  'dismissNotification',
  'gitStatus',
  'gitDiff',
  'gitLog',
  'gitChanges',
  'gitWorktrees',
  'reviewedFiles',
  'setReviewed',
  'listFiles',
  'readFile',
  'readFileRaw',
  'touchedFiles',
  'searchFiles',
  'grepFiles',
  'writeFile',
  'providers',
  'models',
  'commands',
  'settings',
  'updateSettings',
  'devices',
  'health',
  'desktop',
  'enableDesktop',
  'installDesktop',
  'setDesktopDisplay',
])

export interface IpcDeps {
  hosts: HostRegistry
  terminals: TerminalManager
  desktop: DesktopManager
  notifier: Notifier
  prefs: PrefsStore
  themes: ThemeRegistry
  updates: UpdateChecker
  quit: () => void
  /** Whether this platform can show the OS backdrop at all. */
  glassSupported: boolean
  /** Re-applies the window material after the preference changes. */
  onAppearanceChange: () => void
  window: () => BrowserWindow | null
}

/**
 * Wires the renderer to the main process.
 *
 * Everything privileged — device keys, sockets, the daemon's REST API — lives
 * on this side; the renderer only ever asks. Handlers translate thrown errors
 * into a plain shape, because an Error crossing IPC arrives as an unhelpful
 * string otherwise.
 */
export function registerIpc(deps: IpcDeps): void {
  const { hosts, terminals, desktop, notifier, prefs, themes, updates, quit, glassSupported, onAppearanceChange } =
    deps

  const send = (channel: string, payload: unknown): void => {
    const window = deps.window()
    if (window && !window.isDestroyed()) window.webContents.send(channel, payload)
  }

  // Host events reach the popped-out desktops too: each one follows its host's
  // `desktop_state` on its own, with no main window in between.
  const sendHostEvent = (payload: unknown): void => {
    send('hosts:event', payload)
    for (const win of desktop.windows()) win.webContents.send('hosts:event', payload)
  }

  // ─── Hosts ─────────────────────────────────────────────────────────────

  handle('hosts:list', async () => hosts.list())
  handle('hosts:statuses', async () => hosts.statuses())
  handle('hosts:pairLocal', (_e, name?: string) => hosts.pairLocal(name))
  handle('hosts:pairURL', (_e, url: string, name?: string) => hosts.pairURL(url, name))
  handle('hosts:remove', async (_e, id: string) => {
    terminals.closeHost(id)
    desktop.closeHost(id)
    notifier.clearHost(id)
    hosts.remove(id)
  })
  handle('hosts:rename', async (_e, id: string, name: string) => hosts.rename(id, name))

  /**
   * Brings the tray in line with the daemon.
   *
   * Coming back online means whatever happened while offline was missed, and a
   * missed `notification_resolved` leaves an approval on the tray that nothing
   * else will ever take off it.
   */
  const reconcile = async (hostId: string): Promise<void> => {
    try {
      notifier.seed(hostId, await hosts.require(hostId).api.notifications({ status: 'pending' }))
    } catch {
      // Offline again already; the next status change tries once more.
    }
  }

  hosts.on('hosts', (list) => send('hosts:changed', list))
  hosts.on('status', (status: { id: string; state: string }) => {
    send('hosts:status', status)
    if (status.state !== 'online') return
    void reconcile(status.id)
    // The renderer's cache missed the same window the tray did, and it hears
    // nothing from `reconcile`. A synthetic event is how it learns the socket
    // came back — there is no replay buffer to ask (spec 54).
    sendHostEvent({ hostId: status.id, event: { type: 'stream_reconnected', data: {} } })
  })
  hosts.on('event', ({ hostId, event }: { hostId: string; event: { type: string; data: Record<string, unknown> } }) => {
    notifier.handleEvent(hostId, event.type, event.data)
    sendHostEvent({ hostId, event })
  })

  // ─── REST ──────────────────────────────────────────────────────────────

  handle('api:call', async (_e, hostId: string, method: string, args: unknown[]) => {
    if (!API_METHODS.has(method as keyof ApiClient)) {
      throw new Error(`method not exposed: ${method}`)
    }
    const api = hosts.require(hostId).api
    const fn = api[method as keyof ApiClient] as (...a: unknown[]) => Promise<unknown>
    return fn.apply(api, args ?? [])
  })

  // ─── The system file manager ───────────────────────────────────────────

  // Only for a daemon on this machine. A remote host's path names a file on
  // another computer, and showing whatever happens to sit at the same path here
  // would be showing the wrong file with confidence.
  handle('shell:reveal', async (_e, hostId: string, path: string) => {
    if (!hosts.require(hostId).record.local) throw new Error('not a local host')
    shell.showItemInFolder(path)
  })

  // ─── Downloads ─────────────────────────────────────────────────────────

  // Asks where, then streams the file there (spec 67, 2.4). Null when the
  // dialog was waved away. The host's path is POSIX whatever this machine is.
  handle('files:download', async (event, hostId: string, source: string) => {
    const api = hosts.require(hostId).api
    const options = {
      title: 'Download',
      defaultPath: path.join(app.getPath('downloads'), path.posix.basename(source)),
    }
    const parent = BrowserWindow.fromWebContents(event.sender)
    const picked = parent ? await dialog.showSaveDialog(parent, options) : await dialog.showSaveDialog(options)
    if (picked.canceled || !picked.filePath) return null
    const report = (received: number, total: number): void => {
      if (event.sender.isDestroyed()) return
      const progress: DownloadProgress = { path: source, received, total }
      event.sender.send('files:download-progress', progress)
    }
    const bytes = await downloadTo(api, source, picked.filePath, report)
    return { path: picked.filePath, bytes }
  })

  // ─── HTML previews ─────────────────────────────────────────────────────

  // Staged here rather than handed to the frame as a srcdoc, so the page is a
  // document of its own and gets the policy written for it. See stagePreview.
  handle('preview:stage', async (_e, html: string) => stagePreview(html))

  // ─── Notification preferences ──────────────────────────────────────────

  handle('prefs:get', async () => prefs.get())
  handle('prefs:setSound', async (_e, enabled: boolean) => prefs.setSound(enabled))
  handle('prefs:setAlert', async (_e, type: string, enabled: boolean) => prefs.setAlert(type, enabled))
  handle('prefs:reset', async () => prefs.reset())

  // Quitting for real, as opposed to closing the window, which leaves the app
  // on the tray waiting for approvals.
  handle('app:quit', async () => quit())

  // ─── Updates ───────────────────────────────────────────────────────────

  handle('updates:check', async () => updates.check())
  handle('updates:latest', async () => updates.latest())
  handle('updates:dismiss', async (_e, version: string) => updates.dismiss(version))

  // ─── Appearance ────────────────────────────────────────────────────────

  // Every window, not just the main one: the HUD draws its cards from the same
  // variables and would otherwise keep the old theme until it next opened.
  const themePayload = (): {
    theme: unknown
    terminal: unknown
    glass: boolean
    glassSupported: boolean
    proseSize: number
    fonts: { ui: string; code: string; terminal: string }
    sizes: { ui: number; code: number; terminal: number; diff: number; prose: number; title: number }
    density: Density
    statusLine: SegmentId[]
    statusLineSize: number
  } => ({
    theme: themes.active(),
    terminal: themes.activeTerminal(),
    proseSize: themes.getPrefs().proseSize,
    fonts: {
      ui: themes.getPrefs().uiFont,
      code: themes.getPrefs().codeFont,
      terminal: themes.getPrefs().terminalFont,
    },
    sizes: {
      ui: themes.getPrefs().uiScale,
      code: themes.getPrefs().codeSize,
      terminal: themes.getPrefs().terminalSize,
      diff: themes.getPrefs().diffLines,
      prose: themes.getPrefs().proseWidth,
      title: themes.getPrefs().titleSize,
    },
    density: themes.getPrefs().density,
    statusLine: themes.getPrefs().statusLine,
    statusLineSize: themes.getPrefs().statusLineSize,
    // A property of the chosen theme, not a setting of its own: picking a
    // glass theme is the whole of the request. A theme with no backdrop of its
    // own is gated on the platform, because a preference to show a backdrop
    // that does not exist is not showing one.
    glass: themes.active().glass !== null && (themes.active().backdrop !== null || glassSupported),
    glassSupported,
  })

  const broadcastTheme = (): ReturnType<typeof themePayload> => {
    const payload = themePayload()
    for (const win of BrowserWindow.getAllWindows()) {
      if (win.isDestroyed()) continue
      // The interface's size is the window's zoom rather than a font size:
      // every rule in the stylesheet is in px, so scaling one of them scales
      // the text out of the boxes drawn around it.
      win.webContents.setZoomFactor(themes.getPrefs().uiScale / 100)
      win.webContents.send('theme:changed', payload)
    }
    return payload
  }

  themes.onSystemChange(broadcastTheme)

  // Synchronous, and the only channel that is: the preload script reads it
  // before the page has scripts of its own so it can paint the theme onto
  // <html> ahead of the first frame. Going through invoke would put a promise
  // between the document opening and its colours arriving, which is the flash
  // this avoids.
  ipcMain.on('theme:boot', (event) => {
    event.returnValue = themePayload()
  })

  handle('theme:list', async () => themes.list())
  handle('theme:prefs', async () => themes.getPrefs())
  handle('theme:set', async (_e, next: Partial<AppearancePrefs>) => {
    themes.setPrefs(next)
    onAppearanceChange()
    return broadcastTheme()
  })
  handle('theme:reload', async () => {
    themes.reload()
    broadcastTheme()
    return themes.list()
  })

  // The backdrop belongs to the theme, so the picker reads and writes whichever
  // theme is showing rather than a slot of its own.
  const backdropState = (): BackdropState => {
    const theme = themes.active()
    const named = theme.backdrop?.stops ?? null
    return {
      themeId: theme.id,
      themeName: theme.name,
      glass: theme.glass !== null,
      style: theme.backdrop?.style ?? 'desktop',
      intensity: theme.backdrop?.intensity ?? DEFAULT_INTENSITY,
      blur: theme.backdropBlur,
      // Padded to the derived length, so a theme that named two colours still
      // gives the picker a full set of wells to edit.
      palette: theme.backdropPalette.map((derived, i) => named?.[i] ?? derived),
      custom: named !== null,
      image: theme.backdrop?.image ?? null,
      // Offering the desktop where there is no way to show it would be
      // offering an opaque window under a different name.
      desktopSupported: glassSupported,
    }
  }

  handle('theme:backdrop', async () => backdropState())

  /**
   * Picks an image, copies it in, and switches the theme to it in one step.
   *
   * One call rather than a pick followed by a save: a chosen file that failed
   * to become a backdrop would leave a copy in the media directory and nothing
   * pointing at it.
   */
  handle('theme:pickBackdropImage', async () => {
    const parent = deps.window()
    const options = {
      title: 'Choose a backdrop image',
      properties: ['openFile' as const],
      filters: [{ name: 'Images', extensions: ['png', 'jpg', 'jpeg', 'webp'] }],
    }
    const picked =
      parent && !parent.isDestroyed()
        ? await dialog.showOpenDialog(parent, options)
        : await dialog.showOpenDialog(options)
    const source = picked.filePaths[0]
    if (picked.canceled || !source) return backdropState()
    const theme = themes.active()
    themes.setBackdrop(theme.id, {
      style: 'image',
      intensity: theme.backdrop?.intensity ?? DEFAULT_INTENSITY,
      blur: theme.backdropBlur,
      image: themes.importImage(theme.id, source),
    })
    onAppearanceChange()
    broadcastTheme()
    return backdropState()
  })
  handle('theme:setBackdrop', async (_e, spec: BackdropSpec) => {
    themes.setBackdrop(themes.active().id, spec)
    onAppearanceChange()
    broadcastTheme()
    return backdropState()
  })

  // ─── Terminals ─────────────────────────────────────────────────────────

  handle('term:open', (_e, req: Parameters<TerminalManager['open']>[0]) => terminals.open(req))
  handle('term:input', async (_e, tabId: string, data: Uint8Array) => terminals.input(tabId, data))
  handle('term:resize', async (_e, tabId: string, cols: number, rows: number) =>
    terminals.resize(tabId, cols, rows),
  )
  handle('term:close', async (_e, tabId: string) => terminals.close(tabId))
  handle('term:status', async (_e, tabId: string) => terminals.status(tabId))

  terminals.on('output', (payload) => send('term:output', payload))
  terminals.on('status', (payload) => send('term:status', payload))
  terminals.on('exited', (payload) => send('term:exited', payload))
  terminals.on('closed', (payload) => send('term:closed', payload))

  // ─── Remote desktop ────────────────────────────────────────────────────

  // Answered to the window that asked, not to the main one: a popped-out
  // desktop holds its own tunnel.
  handle('desktop:open', (event, req: OpenDesktopRequest) => desktop.open(event.sender, req))
  handle('desktop:close', async (_e, tunnelId: string) => desktop.close(tunnelId))
  handle('desktop:popout', async (_e, hostId: string) => desktop.popOut(hostId))
  // Fire and forget: an acknowledged round trip per mouse move would
  // queue the pointer behind its own acknowledgements.
  ipcMain.on('desktop:send', (_e, tunnelId: string, data: string) => desktop.send(tunnelId, data))
  // The renderer may not read the clipboard itself — the session grants only
  // sanitised writes — and the desktop view asks only while it has focus.
  handle('desktop:clipboardRead', async () => clipboard.readText())
  handle('desktop:clipboardWrite', async (_e, text: string) => clipboard.writeText(text))
}

/**
 * Wraps a handler so failures arrive as {error, status, code} instead of an
 * Error serialised to "Error: …" with the stack glued on.
 */
function handle(
  channel: string,
  fn: (event: IpcMainInvokeEvent, ...args: never[]) => Promise<unknown>,
): void {
  ipcMain.handle(channel, async (event, ...args) => {
    try {
      return { ok: true, value: await fn(event, ...(args as never[])) }
    } catch (err) {
      // Read structurally rather than through `instanceof`. The status is the
      // difference between "the daemon answered no" and "the call never
      // landed", and the retry policy turns on it: a 404 that arrives without
      // one is retried three times before the view is told, which is how a
      // host too old for a feature came to look like a slow one.
      const status = (err as { status?: unknown }).status
      const code = (err as { code?: unknown }).code
      return {
        ok: false,
        error: err instanceof Error ? err.message : String(err),
        status: typeof status === 'number' ? status : undefined,
        code: typeof code === 'string' ? code : undefined,
      }
    }
  })
}
