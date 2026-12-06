import { app, BrowserWindow, globalShortcut, Menu, nativeTheme, net, protocol, session } from 'electron'
import { randomUUID } from 'node:crypto'
import path from 'node:path'
import { pathToFileURL } from 'node:url'

import { DesktopManager } from './desktop.ts'
import { serveFiles } from './files.ts'
import { HostRegistry } from './hosts.ts'
import { Hud } from './hud.ts'
import { Notifier, type NotifyTarget } from './notify.ts'
import { PrefsStore } from './prefs.ts'
import { UpdateChecker } from './updates.ts'
import { TerminalManager } from './terminals.ts'
import { ThemeRegistry } from './themes.ts'
import { registerIpc } from './ipc.ts'
import { FILE_SCHEME } from '../shared/file-scheme.ts'
import { lockNavigation } from './navigation.ts'
import { preferPostQuantum } from './tls.ts'

/** dist/main → dist. The main bundle is CommonJS, so __dirname is the real thing. */
const distDir = path.join(__dirname, '..')
const rendererDir = path.join(distDir, 'renderer')
/** The flame the mobile app uses, for the dock, taskbar and window frame. */
const appIcon = path.join(distDir, 'assets', 'icon.png')

let window: BrowserWindow | null = null
let hosts: HostRegistry | null = null
let terminals: TerminalManager | null = null
let desktop: DesktopManager | null = null
let notifier: Notifier | null = null
let hud: Hud | null = null
let prefs: PrefsStore | null = null
let updates: UpdateChecker | null = null
let themes: ThemeRegistry | null = null
let quitting = false

/** Brings the HUD forward and gives it the keyboard, since it opens unfocused. */
const ANSWER_SHORTCUT = 'CommandOrControl+Shift+A'

/**
 * How a backdrop image reaches the page.
 *
 * The renderer is a file:// document with `img-src 'self'`, which does not
 * cover another file somewhere in the user's home. Rather than widen that to
 * `file:`, which would let anything the page can be talked into requesting read
 * the disk, one scheme serves one directory and refuses everything else.
 *
 * Must be declared before the app is ready, which is why it is out here.
 */
const MEDIA_SCHEME = 'helios-backdrop'

/**
 * Where an HTML preview is served from when the reader has turned scripts on.
 *
 * It needs an origin of its own. A `srcdoc` frame inherits the window's CSP —
 * `script-src 'self'` — so an inline script in one is refused however the
 * sandbox is set, which was measured before this existed. Loosening the
 * window's policy to fix that would make every injected script in the app's own
 * DOM runnable, which is far too much to pay.
 *
 * A document fetched from a scheme is not a local one and does not inherit:
 * it gets the policy in its own response headers. So the preview is served with
 * a policy written for it — scripts yes, network no — and the window keeps the
 * strict one it has.
 */
const PREVIEW_SCHEME = 'helios-preview'

protocol.registerSchemesAsPrivileged([
  { scheme: MEDIA_SCHEME, privileges: { standard: true, secure: true, supportFetchAPI: true } },
  { scheme: PREVIEW_SCHEME, privileges: { standard: true, secure: true } },
  // A host's file, for <video>, <audio> and a large <img> (spec 67). `stream`
  // lets Chromium read the body as it arrives, which seeking depends on.
  { scheme: FILE_SCHEME, privileges: { standard: true, secure: true, supportFetchAPI: true, stream: true } },
])

/**
 * One window at a time. A second launch — or a `helios://` link handed to the
 * OS — focuses the existing one rather than starting a second app with its own
 * set of terminal connections.
 */
if (!app.requestSingleInstanceLock()) {
  app.quit()
} else {
  // Every window, including the HUD and any added later, rather than each one
  // remembering to: see lockNavigation.
  app.on('web-contents-created', (_event, contents) => {
    if (contents.getType() === 'window') lockNavigation(contents)
  })
  app.on('second-instance', (_event, argv) => {
    focusWindow()
    const link = argv.find((arg) => arg.startsWith('helios://'))
    if (link) window?.webContents.send('app:open-pairing', link)
  })
  void start()
}

async function start(): Promise<void> {
  // Before anything opens a connection: see tls.ts.
  preferPostQuantum()
  // A file download is saved through a dialog that suggests its name in
  // Downloads. Electron 35 started taking an XDG portal as old as version 3,
  // which ignores that suggestion; asking for 4 keeps the portal where it can
  // honour it and falls back to the GTK or KDE dialog where it cannot.
  if (process.platform === 'linux') app.commandLine.appendSwitch('xdg-portal-required-version', '4')
  app.setAppUserModelId('dev.helios.desktop')
  if (process.defaultApp) {
    // Development: the executable is Electron itself, so the scheme has to be
    // registered against the script path to round-trip.
    app.setAsDefaultProtocolClient('helios', process.execPath, [path.resolve(process.argv[1] ?? '')])
  } else {
    app.setAsDefaultProtocolClient('helios')
  }

  await app.whenReady()
  hardenSession()
  serveBackdrops()
  servePreviews()

  hosts = new HostRegistry()
  serveFiles(hosts)
  terminals = new TerminalManager(hosts)
  prefs = new PrefsStore()
  prefs.load()
  updates = new UpdateChecker()
  themes = new ThemeRegistry(path.join(distDir, 'themes'))
  themes.load()
  desktop = new DesktopManager(hosts, {
    rendererDir,
    preload: path.join(distDir, 'preload', 'preload.js'),
    icon: appIcon,
    background: () => themes?.active().vars['--surface'] ?? '#101014',
    zoom: () => (themes?.getPrefs().uiScale ?? 100) / 100,
  })
  hud = new Hud(rendererDir, path.join(distDir, 'preload', 'preload.js'), activateNotification)
  // Shared with the tray and the sidebar menu: closing the window leaves the
  // app resident, so quitting has to be something the user asks for by name.
  const quit = (): void => {
    quitting = true
    app.quit()
  }
  notifier = new Notifier(hosts, hud, prefs, activateNotification, openSettings, quit)

  registerIpc({
    hosts,
    terminals,
    desktop,
    notifier,
    prefs,
    themes,
    updates,
    quit,
    glassSupported: GLASS_SUPPORTED,
    onAppearanceChange: applyWindowMaterial,
    window: () => window,
  })

  // The HUD is shown without focus, so nothing reaches its keyboard handlers
  // until the user asks for it.
  globalShortcut.register(ANSWER_SHORTCUT, () => hud?.focus())
  hosts.load()
  // Packaged macOS builds take the icon from the bundle; an unpackaged run
  // would otherwise sit in the dock as a generic Electron diamond.
  if (process.platform === 'darwin' && !app.isPackaged) {
    void app.dock?.setIcon(appIcon)
  }
  notifier.installTray(path.join(distDir, 'assets'))
  Menu.setApplicationMenu(buildMenu())

  createWindow()

  app.on('activate', () => {
    if (BrowserWindow.getAllWindows().length === 0) createWindow()
    else focusWindow()
  })
  app.on('open-url', (event, url) => {
    event.preventDefault()
    focusWindow()
    window?.webContents.send('app:open-pairing', url)
  })
  app.on('before-quit', () => {
    quitting = true
    terminals?.closeAll()
    desktop?.closeAll()
    notifier?.destroy()
    hud?.destroy()
    globalShortcut.unregisterAll()
  })
  // The tray is the point of staying resident: closing the window should not
  // stop approvals from arriving.
  app.on('window-all-closed', () => {
    if (process.platform !== 'darwin' && quitting) app.quit()
  })
}

/**
 * The OS backdrop, and whether it is showing.
 *
 * Only macOS: this is the system's own material behind the window, not a blur
 * of our own making, so on Tahoe it is Liquid Glass without us drawing any of
 * it. Windows has an equivalent in `setBackgroundMaterial`, but not one this
 * can be tested against here.
 */
const GLASS_SUPPORTED = process.platform === 'darwin'

function glassOn(): boolean {
  const theme = themes?.active()
  if (!theme?.glass) return false
  // A theme that carries its own gradient needs nothing from the OS, so it is
  // glass on every platform. One that does not is asking for the desktop, which
  // only macOS can hand over.
  return theme.backdrop !== null || GLASS_SUPPORTED
}

/** Whether the window itself has to let anything through to show the backdrop. */
function vibrancyOn(): boolean {
  return GLASS_SUPPORTED && glassOn() && themes?.active().backdrop === null
}

/**
 * Applies the backdrop, and tells AppKit which appearance to draw it in.
 *
 * The material takes its light or dark form from the app's appearance, not from
 * our stylesheet, so a user who has pinned a dark theme under a light system
 * would otherwise get a white pane behind a dark app. Setting `themeSource`
 * from the same preference keeps the two in step; when the preference is
 * 'system' both sides defer to the OS and nothing is overridden.
 */
function applyWindowMaterial(): void {
  if (!themes) return
  nativeTheme.themeSource = themes.getPrefs().mode
  if (!window || window.isDestroyed()) return
  const clear = vibrancyOn()
  // An opaque background sits in front of the material and hides it, so a
  // window showing the desktop has to stop painting one. A window painting its
  // own gradient keeps it: the renderer draws over it either way, and a clear
  // window would show the desktop through the app's own backdrop.
  window.setBackgroundColor(clear ? '#00000000' : (themes.active().vars['--surface'] ?? '#101014'))
}

function createWindow(): void {
  window = new BrowserWindow({
    width: 1440,
    height: 900,
    minWidth: 900,
    minHeight: 560,
    show: false,
    icon: appIcon,
    // The frame is painted before the renderer runs, so it has to come from the
    // theme too or the window flashes the old dark grey on every open.
    backgroundColor: vibrancyOn() ? '#00000000' : (themes?.active().vars['--surface'] ?? '#101014'),
    // Asked for at creation whatever the theme currently says, because a window
    // born opaque cannot be made translucent afterwards: AppKit fixes that at
    // creation, and switching to the desktop backdrop would do nothing until
    // the app was restarted. The material is always there; what decides whether
    // it is seen is the background painted in front of it, which
    // applyWindowMaterial does change at runtime.
    ...(GLASS_SUPPORTED ? { vibrancy: 'under-window' as const } : {}),
    titleBarStyle: process.platform === 'darwin' ? 'hiddenInset' : 'default',
    webPreferences: {
      preload: path.join(distDir, 'preload', 'preload.js'),
      contextIsolation: true,
      nodeIntegration: false,
      sandbox: true,
      // A window that is never shown counts as hidden, and Chromium throttles
      // a hidden renderer's timers to about one a second. Harmless for a
      // minimised app and ruinous under test, where it turns a three-minute
      // suite into a quarter of an hour of nothing happening.
      backgroundThrottling: process.env.HELIOS_E2E_HIDDEN !== '1',
      webviewTag: false,
      spellcheck: false,
    },
  })

  // Under test the window is driven through the debug protocol and never
  // looked at, so showing it only steals focus from whatever the developer is
  // doing — once per spec, and the suite is over a hundred of them. It still
  // renders and still screenshots; it is simply never brought to the front.
  window.once('ready-to-show', () => {
    if (process.env.HELIOS_E2E_HIDDEN === '1') return
    window?.show()
  })

  /*
   * The close button puts the window away; it does not end the app.
   *
   * Staying resident is the point of the tray, and tearing the window down took
   * every terminal with it — so the app that was still "running" had dropped
   * exactly the connections it was staying alive to keep. Hiding keeps them,
   * and reopening is then instant rather than a reconnect.
   *
   * The dock icon goes with the window. An icon in the dock says there is
   * something to switch to, and after this there is not: the tray is where the
   * app now lives, and it has an Open Helios item to come back through.
   */
  window.on('close', (event) => {
    if (quitting) return
    event.preventDefault()
    window?.hide()
    if (process.platform === 'darwin') app.dock?.hide()
  })

  window.on('closed', () => {
    window = null
  })


  // Per load rather than once: the zoom factor belongs to the page, so after a
  // reload the window would come back at 100% while the setting said otherwise.
  window.webContents.on('did-finish-load', () => {
    const scale = themes?.getPrefs().uiScale
    if (scale) window?.webContents.setZoomFactor(scale / 100)
  })

  void window.loadFile(path.join(rendererDir, 'index.html'))
}

function hardenSession(): void {
  // The renderer loads from file:// and talks to the daemon only through IPC,
  // so it needs no network of its own — and saying so means an injected script
  // has nowhere to send anything.
  session.defaultSession.webRequest.onHeadersReceived((details, callback) => {
    // A preview is served with a policy written for it, and this hook runs over
    // every response — so without this it would be overwritten by the window's,
    // and the whole point of giving the page an origin would be lost. Measured
    // the hard way: the frame reported "violates script-src 'self'".
    if (details.url.startsWith(`${PREVIEW_SCHEME}://`)) {
      callback({ responseHeaders: details.responseHeaders })
      return
    }
    callback({
      responseHeaders: {
        ...details.responseHeaders,
        'Content-Security-Policy': [
          "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
            // blob: is the picture the files panel builds from bytes it read
            // over IPC (spec 65, 2.2). Without it every raw-read image was
            // refused and drew as a broken one (spec 67).
            `img-src 'self' data: blob: ${MEDIA_SCHEME}: ${FILE_SCHEME}:; font-src 'self' data:; connect-src 'none'; ` +
            // A host's media, through the scheme that adds the key in this
            // process. The preview's own policy does not name it.
            `media-src 'self' ${FILE_SCHEME}:; ` +
            // Framing that one scheme, and nothing else. This is what lets a
            // preview be a document of its own rather than a srcdoc that has
            // to live under the policy above. `script-src` stays 'self'.
            `frame-src ${PREVIEW_SCHEME}:; ` +
            // The highlighting worker, which is a file beside the bundle.
            "worker-src 'self'; " +
            "object-src 'none'; base-uri 'none'; form-action 'none'",
        ],
      },
    })
  })

  // Copy buttons go through navigator.clipboard, which asks for this before
  // every write; everything else the renderer could ask for it has no use for.
  session.defaultSession.setPermissionRequestHandler((_wc, permission, callback) =>
    callback(permission === 'clipboard-sanitized-write'),
  )
}

/**
 * Serves the backdrop images the user has imported, and nothing else.
 *
 * The path is resolved and then checked to be inside the directory, so a
 * request dressed up with `..` lands outside and is refused rather than
 * followed.
 */
/**
 * Pages staged for the preview scheme, newest last, by token.
 *
 * Bounded: a preview is read once, immediately, and holding every page a
 * session ever rendered would be a slow leak of whatever those pages weighed.
 */
const previews = new Map<string, string>()
const PREVIEW_LIMIT = 4

export function stagePreview(html: string): string {
  const token = randomUUID()
  previews.set(token, html)
  while (previews.size > PREVIEW_LIMIT) {
    const oldest = previews.keys().next().value
    if (oldest === undefined) break
    previews.delete(oldest)
  }
  return `${PREVIEW_SCHEME}://page/${token}`
}

/**
 * Serves a staged page under a policy of its own.
 *
 * Scripts may run — that is the point of the opt-in — and nothing else is
 * permitted. `default-src 'none'` with no `connect-src` of its own means fetch,
 * XHR, websockets and beacons are all refused, so a script can compute and draw
 * and has nowhere to send anything.
 */
function servePreviews(): void {
  protocol.handle(PREVIEW_SCHEME, (request) => {
    const token = decodeURIComponent(new URL(request.url).pathname).replace(/^\/+/, '')
    const html = previews.get(token)
    if (html === undefined) return new Response('not found', { status: 404 })
    return new Response(html, {
      headers: {
        'Content-Type': 'text/html; charset=utf-8',
        'Content-Security-Policy':
          "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; " +
          "img-src data:; font-src data:; form-action 'none'; base-uri 'none'",
      },
    })
  })
}

function serveBackdrops(): void {
  const root = ThemeRegistry.mediaDir()
  protocol.handle(MEDIA_SCHEME, async (request) => {
    const name = decodeURIComponent(new URL(request.url).pathname).replace(/^\/+/, '')
    const file = path.resolve(root, name)
    if (file !== path.join(root, path.basename(file))) return new Response('not found', { status: 404 })
    return net.fetch(pathToFileURL(file).toString())
  })
}

function focusWindow(): void {
  // Put the icon back before the window, so the app is a switchable one again
  // by the time it appears.
  if (process.platform === 'darwin') void app.dock?.show()
  if (!window) {
    createWindow()
    return
  }
  if (window.isMinimized()) window.restore()
  window.show()
  window.focus()
}

function openSettings(): void {
  focusWindow()
  window?.webContents.send('app:open-settings')
}

function activateNotification(target: NotifyTarget): void {
  focusWindow()
  if (target.sessionId) window?.webContents.send('app:activate-notification', target)
}

function buildMenu(): Menu {
  const isMac = process.platform === 'darwin'
  return Menu.buildFromTemplate([
    ...(isMac
      ? [
          {
            role: 'appMenu' as const,
            submenu: [
              { role: 'about' as const },
              { type: 'separator' as const },
              {
                label: 'Settings…',
                accelerator: 'CmdOrCtrl+,',
                click: openSettings,
              },
              { type: 'separator' as const },
              { role: 'services' as const },
              { type: 'separator' as const },
              { role: 'hide' as const },
              { role: 'hideOthers' as const },
              { role: 'unhide' as const },
              { type: 'separator' as const },
              { role: 'quit' as const },
            ],
          },
        ]
      : []),
    {
      label: 'File',
      submenu: [
        {
          label: 'New Session…',
          accelerator: 'CmdOrCtrl+N',
          click: () => window?.webContents.send('app:activate-notification', { command: 'new-session' }),
        },
        ...(isMac
          ? []
          : [
              { label: 'Settings…', accelerator: 'CmdOrCtrl+,', click: openSettings },
            ]),
        { type: 'separator' as const },
        isMac ? { role: 'close' as const } : { role: 'quit' as const },
      ],
    },
    { role: 'editMenu' },
    {
      label: 'View',
      submenu: [
        { role: 'reload' as const },
        { role: 'toggleDevTools' as const },
        { type: 'separator' as const },
        { role: 'resetZoom' as const },
        { role: 'zoomIn' as const },
        { role: 'zoomOut' as const },
        { type: 'separator' as const },
        { role: 'togglefullscreen' as const },
      ],
    },
    { role: 'windowMenu' },
  ])
}
