// Wire types for the daemon's REST API. These mirror the Go structs in
// internal/store and internal/server; field names are the JSON tags, not the
// Go names, and optional fields are optional here for the same reason they are
// pointers there.

import type { SegmentId } from './status-line.ts'
import type { BackdropStyle } from './theme/vscode.ts'

export interface Session {
  session_id: string
  source: string
  cwd: string
  project: string
  title?: string
  transcript_path?: string
  model?: string
  status: SessionStatus
  last_event?: string
  last_event_at?: string
  last_user_message?: string
  pinned: boolean
  /** Place in a hand-arranged list; only meaningful in manual sort mode.
   *  Absent from a daemon older than the feature, which sorts by activity. */
  sort_order?: number
  permission_mode?: string
  /** Socket path of the live terminal host, injected by the daemon. Absent means cold. */
  terminal?: string
  /** Resident memory of the live terminal's process tree. Absent when cold. */
  memory_bytes?: number
  created_at: string
  ended_at?: string
  supports_prompt_queue: boolean
  /** The one group this session is filed under. */
  group_key?: string
  /** That group and its ancestors, outermost first, resolved by the daemon so
   *  no client walks the tree itself. Absent unless the request asked for
   *  grouping, so a client that does not group is served what it always was. */
  group_path?: SessionGroup[]
  /** The session this one's conversation was copied from. Absent for a session
   *  started from nothing. A fork of a fork names the fork, so the whole tree
   *  is this one field.
   *
   *  A fork is not an independent row: it renders under its parent, it has no
   *  group or sort position of its own, and no gesture separates the two.
   *  See docs/specs/64-session-forking.md. */
  forked_from?: string
  /** When the branch was taken. Orders siblings. */
  forked_at?: string
  /** How the fork was given somewhere to work: "worktree" for ground of its
   *  own, "same" for the parent's folder. */
  fork_workspace?: string
  /** How many sessions name this one as their parent. Direct children only, so
   *  a chain three deep still reads 1. */
  fork_count?: number
  /** The top of this session's fork chain; itself when it is a root. */
  root_session_id?: string
}

/** One node of the grouping tree. Position is its place among its own siblings,
 *  so two groups under different parents may share a number. */
export interface SessionGroup {
  key: string
  name: string
  position: number
  /** Empty for a root. Present on the catalogue, absent on a resolved path. */
  parent?: string
}

/**
 * A saved prompt with something that decides when it runs.
 *
 * One of four things decides: a cron expression (timer), a single moment
 * (once), a command checked on a cron (monitor), or another job finishing
 * (after). `kind` says which, and the fields for the other three are empty.
 */
export interface Schedule {
  id: string
  name: string
  kind: 'timer' | 'once' | 'monitor' | 'after'
  enabled: boolean
  cron?: string
  tz?: string
  run_at?: string
  after_id?: string
  after_when?: 'success' | 'any'
  after_session?: string
  mode: 'new' | 'resume'
  prompt: string
  cwd?: string
  provider?: string
  model?: string
  permission_mode?: string
  target_session?: string
  check_cmd?: string
  check_file?: string
  check_args?: string[]
  check_match?: string
  next_run_at?: string
  last_fired_at?: string
  last_session_id?: string
  /** running until the session it started goes idle, then ok. */
  last_status?: 'running' | 'ok' | 'failed' | 'missed' | 'blocked'
  last_error?: string
  done_at?: string
  last_check_at?: string
  last_check_exit?: number
  last_check_out?: string
  /** Consecutive failures, so a list can say "failing for six nights". */
  fail_streak: number
  failing_since?: string
  /** How often it has fired today, which is how a runaway monitor is noticed. */
  fires_today: number
  fires_day?: string
  created_at: string
}

/** What a check saw, when it was run by hand from the editor. */
export interface CheckResult {
  exit: number
  output: string
  matched: boolean
  failed: boolean
  error?: string
}

export type SessionStatus =
  | 'starting'
  | 'active'
  | 'idle'
  | 'waiting_permission'
  | 'waiting_input'
  | 'compacting'
  | 'ended'
  | 'terminated'
  | 'error'

/** Statuses in which the agent is mid-turn and a restart would lose work. */
export const BUSY_STATUSES: ReadonlySet<string> = new Set([
  'active',
  'starting',
  'compacting',
  'waiting_permission',
])

/** A live terminal host is attached. Absent means the session is cold. */
export function hasTerminal(session: Session): boolean {
  return Boolean(session.terminal)
}

/**
 * The one final state. The daemon refuses prompts for a terminated session
 * outright (internal/server/api.go, session-send returns 409 session_terminated)
 * and POST /resume is the only way back — waking it would revive the process
 * but leave the record terminated, so every prompt would still be refused.
 */
export function isTerminated(session: Session): boolean {
  return session.status === 'terminated'
}

/**
 * Alive on paper with no host to run in: evicted, or the daemon restarted
 * under it. Nothing resurrects a host on its own, but anything that needs one
 * — a prompt, a terminal, a resume — brings it back in place.
 *
 * Mirrors Session.needsRecovery in mobile/lib/models/session.dart.
 */
export function needsRecovery(session: Session): boolean {
  return !hasTerminal(session) && !isTerminated(session)
}

/** Resume relaunches the agent and moves the session back to idle. */
export function canResume(session: Session): boolean {
  return isTerminated(session)
}

/** Display label: the generated title, else the last prompt, else the directory. */
export function sessionLabel(session: Session): string {
  const title = session.title?.trim()
  if (title) return title
  const message = session.last_user_message?.trim()
  if (message) return message.length > 60 ? `${message.slice(0, 60)}…` : message
  return session.project || session.cwd || session.session_id.slice(0, 8)
}

/** Status wording, matching the mobile app's session cards. */
export function statusLabel(status: string): string {
  switch (status) {
    case 'waiting_permission':
      return 'Needs approval'
    case 'waiting_input':
      return 'Needs input'
    default:
      return status.charAt(0).toUpperCase() + status.slice(1)
  }
}

/**
 * The model, without what the provider beside it already said.
 *
 * The ids are qualified for an API, not for a list: `claude-opus-5` under a
 * provider called `claude` spends half its width repeating the word next to
 * it, and `claude-haiku-4-5-20251001` spends the rest on a release date that
 * distinguishes nothing here. Callers keep the full id in a tooltip.
 */
export function shortModel(model: string, source: string): string {
  const withoutVendor = model.startsWith(`${source}-`) ? model.slice(source.length + 1) : model
  // A trailing release date, but not a version: 20251001 is a date, 4-5 is not.
  return withoutVendor.replace(/-\d{8}$/, '')
}

/** Permission modes as a list can afford to say them. */
export function shortMode(mode: string): string {
  switch (mode) {
    case 'acceptEdits':
      return 'accept'
    case 'bypassPermissions':
      return 'bypass'
    default:
      return mode
  }
}

/** Compact relative time — "3m", "2h", "5d" — as on the mobile cards. */
export function timeAgo(iso?: string): string {
  if (!iso) return ''
  const then = Date.parse(iso)
  if (Number.isNaN(then)) return ''
  const seconds = Math.max(0, Math.round((Date.now() - then) / 1000))
  if (seconds < 60) return `${seconds}s`
  const minutes = Math.round(seconds / 60)
  if (minutes < 60) return `${minutes}m`
  const hours = Math.round(minutes / 60)
  if (hours < 24) return `${hours}h`
  return `${Math.round(hours / 24)}d`
}

/** The last two path segments, which is as much as a narrow card can show. */
export function shortCwd(cwd: string): string {
  const parts = cwd.split('/').filter(Boolean)
  return parts.length <= 2 ? cwd : `…/${parts.slice(-2).join('/')}`
}

/** internal/store/sessions.go:258 — one directory Helios has seen sessions in. */
export interface DirectoryInfo {
  cwd: string
  project: string
  session_count: number
  active_count: number
}

/** internal/store/notifications.go:8. `type` is provider-scoped, e.g. claude.permission. */
export interface Notification {
  id: string
  source: string
  source_session: string
  cwd: string
  type: string
  status: 'pending' | 'approved' | 'denied' | 'answered' | 'dismissed' | 'expired'
  title?: string
  detail?: string
  /** JSON blob whose shape depends on `type`; parsed lazily by the panel. */
  payload?: string
  response?: string
  resolved_at?: string
  resolved_source?: string
  created_at: string
  /** Injected into SSE notification events so a client can tell if the session is live. */
  terminal?: string
}

/** Payload of a claude.permission notification, once parsed. */
export interface PermissionPayload {
  tool_name?: string
  tool_input?: Record<string, unknown>
  session_id?: string
  cwd?: string
  suggestions?: unknown
}

/** Payload of a claude.question notification, once parsed. */
export interface QuestionPayload {
  questions?: {
    header?: string
    question: string
    multi_select?: boolean
    options?: { label: string; description?: string }[]
  }[]
}

/** internal/transcript/reader.go:22 */
export interface TranscriptMessage {
  /** Position in the whole transcript, not in the page. */
  seq: number
  role: 'user' | 'assistant' | 'tool' | 'system' | string
  content?: string
  tool?: string
  summary?: string
  success?: boolean
  metadata?: Record<string, unknown>
  timestamp: string
}

export interface TranscriptPage {
  messages: TranscriptMessage[]
  total: number
  returned: number
  offset: number
  has_more: boolean
  /** Which parse the seq numbers count against. */
  epoch?: string
  /**
   * Set when a delta was asked for under an epoch that no longer holds. The
   * messages are then a fresh newest page and replace what the caller holds.
   */
  epoch_changed?: boolean
}

/** internal/store/sessions.go:64 */
export interface Subagent {
  agent_id: string
  parent_session_id: string
  agent_type?: string
  description?: string
  status: string
  transcript_path?: string
  created_at: string
  ended_at?: string
}

/** internal/server/git.go:11 */
export interface GitChange {
  path: string
  status: string
}

export interface GitStatus {
  root: string
  branch: string
  dirty: boolean
  ahead: number
  behind: number
  staged: GitChange[]
  unstaged: GitChange[]
  untracked: GitChange[]
}

export interface GitDiff {
  file: string
  language: string
  diff: string
  stat: string
}

/**
 * One live terminal host. A session's agent runs in the one whose id is the
 * session id; shells the user opens beside it carry that id with an index
 * appended, which is how the daemon tells them apart without a second table.
 */
export interface TerminalInfo {
  id: string
  parent: string
  kind: 'agent' | 'shell'
  socket: string
  cwd: string
  pid: number
}

export interface Worktree {
  path: string
  branch: string
  is_main: boolean
  head?: string
  subject?: string
  /** ISO-8601 date of the last commit — what "last touched" orders by. */
  date?: string
  detached: boolean
  locked: boolean
  ahead: number
  behind: number
  /** A count of changed files, not a flag: "7 touched" says an agent is mid-flight. */
  dirty: number
  /** What ahead and behind were measured against. */
  base?: string
}

/**
 * Most recently committed first. Worktrees with no date — pruned, or past the
 * detail cap the daemon enforces — keep their listing order at the end.
 */
export function byLastTouched(worktrees: Worktree[]): Worktree[] {
  return worktrees
    .map((worktree, index) => ({ worktree, index }))
    .sort((a, b) => {
      const da = Date.parse(a.worktree.date ?? '')
      const db = Date.parse(b.worktree.date ?? '')
      if (Number.isNaN(da) || Number.isNaN(db)) {
        if (Number.isNaN(da) && Number.isNaN(db)) return a.index - b.index
        return Number.isNaN(da) ? 1 : -1
      }
      return db - da || a.index - b.index
    })
    .map((entry) => entry.worktree)
}

/** Matches a worktree on branch, path or last commit subject. */
export function matchesWorktree(worktree: Worktree, query: string): boolean {
  const needle = query.trim().toLowerCase()
  if (!needle) return true
  return (
    worktree.branch.toLowerCase().includes(needle) ||
    worktree.path.toLowerCase().includes(needle) ||
    (worktree.subject ?? '').toLowerCase().includes(needle)
  )
}

/** internal/server/githistory.go:35 */
export interface Commit {
  sha: string
  short: string
  author: string
  date: string
  subject: string
  files: number
  insertions: number
  deletions: number
}

export interface GitLog {
  root: string
  branch: string
  base: string
  /** 'branch' is base..HEAD; 'all' is the whole history. */
  scope: 'branch' | 'all'
  commits: Commit[]
  has_more: boolean
}

/** Which revision of a file a diff is asked for. */
export interface DiffAt {
  from?: string
  to?: string
  staged?: boolean
  untracked?: boolean
  mergeBase?: boolean
}

export interface LogOpts {
  base?: string
  all?: boolean
  limit?: number
  skip?: number
}

export interface GrepOpts {
  regex?: boolean
  caseSensitive?: boolean
  /** Whole words only: `rg -w`. Ignored by a daemon older than spec 65. */
  word?: boolean
  /** Comma-separated globs, `!` in front to exclude: `rg -g` each. */
  glob?: string
  limit?: number
}

export interface CommitFile {
  path: string
  /** Set on a rename or a copy. */
  from?: string
  status: string
  insertions: number
  deletions: number
}

export interface GitChanges {
  from: string
  to: string
  single: boolean
  subject?: string
  body?: string
  author?: string
  date?: string
  parents?: string[]
  files: CommitFile[]
  insertions: number
  deletions: number
  truncated: boolean
}

/** internal/server/files.go:16 */
export interface FileEntry {
  name: string
  path: string
  is_dir: boolean
  size: number
  mod_time: string
  /**
   * Left out of the search index by .gitignore. Present only when the daemon's
   * index for the root is warm, so absent means "not known", not "tracked".
   */
  ignored?: boolean
}

export interface FileContent {
  path: string
  size: number
  mod_time: string
  /** Base64 when `encoding` says so; the file's own text otherwise. */
  content: string
  /**
   * How to read `content`. Present only when the caller asked with
   * `?encoding=auto`, and absent from a daemon older than that parameter — in
   * which case a file that is not UTF-8 has already lost its bytes to the JSON
   * encoder, and the NUL check is all a client has.
   */
  encoding?: 'utf8' | 'base64' | 'binary'
  /** The daemon's weak validator, `W/"<size>-<mtime>"`. Absent from older daemons. */
  etag?: string
  /**
   * The file's own bytes, when it was read raw and is not text. `content` is
   * empty then: a picture is drawn from these without a base64 round trip.
   */
  bytes?: ArrayBuffer
}

/**
 * One raw read, as the main process hands it over.
 *
 * `body` crosses the bridge as an ArrayBuffer, which structured clone copies
 * without parsing anything. A 304 carries no body: the caller already has it.
 */
export interface RawFile {
  status: 200 | 304
  etag?: string
  modTime: string
  size: number
  contentType: string
  encoding: 'utf8' | 'binary'
  body: ArrayBuffer
}

/** One file a session's tool calls wrote. internal/server, spec 65 B6. */
export interface TouchedFile {
  path: string
  last_at: string
  tool: string
  count: number
  /** 1-based line of the last edit, when the daemon could find it. */
  line?: number
  deleted?: boolean
}

/**
 * A channel: several sessions and the person, with one conversation running
 * through it. internal/store/channels.go.
 */
export interface Channel {
  id: string
  /** Empty for a channel that is only its members. */
  name: string
  /** Session ids, in the order they joined. */
  members: string[]
  /** Session id → the title it is shown by, resolved by the daemon. */
  titles: Record<string, string>
  created_by: string
  created_at: string
  /** What this reader has not seen. */
  unread: number
  /** Of the unread, how many named this reader. Worth stopping for. */
  mentions: number
  /** Session id → the handle it answers to when addressed with @. */
  slugs: Record<string, string>
  /** Closed: still readable, but it takes no more messages and delivers nothing. */
  archived: boolean
}

export interface ChannelMessage {
  id: string
  /** 'user', or 'session:<id>'. */
  author: string
  /** What to show it as: 'user', or the session's title. */
  from: string
  body: string
  urgent?: boolean
  created_at: string
  /** Empty on the spine, else the message this one hangs off. */
  thread_root?: string
  /** Readers this named, in author form, resolved by the daemon. */
  mentions?: string[]
  /** How many replies hang off this one. Spine messages only. */
  reply_count?: number
  /** Who has replied, by the name they are shown as. */
  reply_authors?: string[]
}

/** internal/server/filesearch.go — one quick-open candidate. */
export interface FileMatch {
  path: string
  rel: string
  score: number
  /** UTF-16 offsets into `rel` of each matched query character. Spec 65. */
  positions?: number[]
}

export interface FileSearchResult {
  /** Where the search ran. Not the requested root when the query named a directory. */
  root: string
  /** `path` when the query named a real directory and was searched there. */
  resolved_from: 'query' | 'path'
  matches: FileMatch[]
  scanned: number
  truncated: boolean
  /** Served from an index still being built; ask again shortly. */
  indexing?: boolean
}

/** internal/server/filesearch.go — one find-in-files hit. */
export interface GrepMatch {
  path: string
  rel: string
  line: number
  column: number
  text: string
  /** UTF-16 [start, end) offsets of each match in `text`. Spec 65. */
  ranges?: [number, number][]
}

export interface GrepResult {
  root: string
  matches: GrepMatch[]
  truncated: boolean
}

export interface WriteResult {
  path: string
  size: number
  mod_time: string
  etag?: string
}

/** internal/provider/provider.go */
export interface ProviderInfo {
  id: string
  name: string
  icon: string
  /** Derived by the daemon from the interfaces the provider implements, so a
   *  provider cannot claim something it has not got. Optional here because an
   *  older daemon answers without the newer flags. */
  capabilities: { prompt_queue: boolean; fork?: boolean }
  /**
   * Served rather than hardcoded: the vocabulary is the CLI's, and it has
   * already gained a mode between releases.
   */
  permission_modes?: string[]
  /**
   * Whether a session started now would work: the agent installed, its hooks
   * written and current. Session creation offers only ready providers, so a
   * user is never given a choice that fails; `helios start` shows them all
   * and uses `blocker` to say what is missing.
   */
  ready?: boolean
  blocker?: string
  hint?: string
}

export interface ModelInfo {
  id: string
  name: string
  description: string
  context_window?: string
}

export interface CommandInfo {
  name: string
  description?: string
  provider?: string
}

export interface DeviceInfo {
  kid: string
  name?: string
  platform?: string
  status: string
  created_at?: string
  last_seen?: string
}

/** A daemon the app is connected to. The device key lives in safeStorage, not here. */
export interface HostRecord {
  id: string
  name: string
  url: string
  device_id: string
  /** True when the daemon is on this machine, so terminals dial the unix socket. */
  local: boolean
  /** `sha256/<base64>` of the host's TLS key, from the pairing link. Set only
   *  for a LAN host serving its own certificate; it replaces CA trust (spec 68). */
  pin?: string
}

export type HostConnectionState = 'connecting' | 'online' | 'offline' | 'unpaired'

export interface HostStatus {
  id: string
  state: HostConnectionState
  error?: string
  /** What the daemon reports over /api/health. Absent while connecting, and on
   *  a daemon old enough not to report one — which is itself a sign it is
   *  behind, but not one worth guessing a number from. */
  version?: string
}

/** Terminal tab lifecycle, as reported to the renderer. */
export interface TabStatus {
  state: 'connecting' | 'live' | 'reconnecting' | 'closed'
  hostState?: string
  writer?: string
  viewers?: number
  cols?: number
  rows?: number
  detail?: string
}

/**
 * internal/server/sse.go:11. The daemon writes the type as the SSE event name
 * and the payload as data, so `data` is the Go Data field verbatim.
 */
export interface SSEEvent {
  type: string
  data: Record<string, unknown>
}

/**
 * Per-machine notification preferences. Alerting only: a silenced type still
 * raises its HUD card and its tray entry, it just makes no sound.
 */
export interface NotificationPrefs {
  sound: boolean
  alerts: Record<string, boolean>
}

/**
 * Per-machine appearance. Two theme slots rather than one so that following the
 * OS has both a light and a dark answer to give; `mode` decides which slot is
 * read, and 'system' hands that decision to the OS.
 */
export interface AppearancePrefs {
  mode: 'system' | 'light' | 'dark'
  lightTheme: string
  darkTheme: string
  /** A theme id, or 'match' to follow whichever UI theme is active. */
  terminalTheme: string
  /** Body size of rendered markdown, in px; headings and tables scale with it. */
  proseSize: number
  /** Font ids from shared/fonts.ts, one per slot the reader can set. */
  uiFont: string
  codeFont: string
  terminalFont: string
  /** Scale of the whole window, as a percentage. The interface's size control. */
  uiScale: number
  /** Size of code blocks and diffs, in px. */
  codeSize: number
  /** Size of the text inside the terminal panes, in px. */
  terminalSize: number
  /** How many lines of a patch the transcript shows before offering the rest. */
  diffLines: number
  /** Reading width for the agent's prose, as a percentage of the panel. */
  proseWidth: number
  /** How much of a session the sidebar shows: everything, or one line each. */
  density: Density
  /** Size of the session title in the sidebar, in px. */
  titleSize: number
  /** Which segments the session status line draws, in the order it draws them. */
  statusLine: SegmentId[]
  /** Text size of the status line, in px. The bar's height follows it. */
  statusLineSize: number
}

export type Density = 'comfortable' | 'compact'

/**
 * Which settings pane is open.
 *
 * Here rather than beside the panes themselves: the section list is drawn by
 * the sidebar and the pane by the main panel, so the state that joins them
 * lives in the store, which cannot import a component.
 */
export type SettingsSection = 'appearance' | 'sessions' | 'terminal' | 'notifications' | 'hosts'

/**
 * What the backdrop picker shows, for whichever theme is active.
 *
 * Not part of AppearancePrefs: the backdrop is saved into the theme file, since
 * a gradient drawn from one theme's palette means nothing under another.
 */
export interface BackdropState {
  themeId: string
  themeName: string
  /** False for an opaque theme, where a backdrop would never be seen. */
  glass: boolean
  style: BackdropStyle
  intensity: number
  /** How far the glass surfaces blur what is behind them, in px. */
  blur: number
  /** What the gradients are drawn from, whether named by the theme or derived. */
  palette: string[]
  /** True when those colours were named rather than derived from the theme. */
  custom: boolean
  /** File name of the chosen image, or null where none has been imported. */
  image: string | null
  /** Whether this platform can show the desktop behind the window. */
  desktopSupported: boolean
}

/** A theme as the picker lists it; `swatch` is a handful of representative colours. */
export interface ThemeSummary {
  id: string
  name: string
  mode: 'dark' | 'light'
  swatch: string[]
}

/** What a host's warm pool costs, and what the machine behind it has left.
 *  The daemon evicts nothing, so `budget` is only the point past which it is
 *  worth telling the user. */
export interface HostStats {
  warm: number
  warm_rss: number
  budget: number
  /** One-minute load average over the core count: 1 means saturated. */
  load: number
  memory_used: number
  memory_total: number
}

/** One release, as its author wrote it up. */
export interface ReleaseNote {
  version: string
  /** The release body, in GitHub markdown. Empty when the author wrote none. */
  body: string
  url: string
  publishedAt: string
}

/** A release newer than what is running, and where to get it. */
export interface UpdateInfo {
  version: string
  url: string
  /** Every release between the one running and this one, newest first — what
   *  arrives on updating, rather than only the name of the last of them. */
  notes: ReleaseNote[]
}

/** Where a host's remote desktop stands (spec 66, D3). */
export type DesktopPhase = 'missing' | 'installing' | 'starting' | 'ready' | 'failed' | 'unsupported'

/** One step of the install, in the order the daemon runs them (spec 66, D4). */
export interface DesktopStep {
  id: string
  label: string
  state: 'pending' | 'running' | 'done' | 'skipped' | 'failed'
  /** The last line of output, while the step runs or once it has failed. */
  line: string
}

/** `GET /api/desktop`, and the body of every `desktop_state` event. */
export interface DesktopState {
  /** False when the host has remote desktop turned off. Absent on daemons
   *  from before the switch, which had it on whenever they had the routes. */
  enabled?: boolean
  state: DesktopPhase
  missing: string[]
  /** `sudo -n true` works, so the daemon can install without asking. */
  can_install: boolean
  install_command: string
  display: string
  /** The session's Xft/DPI, 0 when unknown. */
  dpi: number
  viewers: number
  /** Plain words, when the state is failed. */
  error: string
  steps: DesktopStep[]
}
