// A daemon the app can be pointed at, with none of a daemon behind it.
//
// The end-to-end tests are about what the UI does when the user moves between
// sessions, and a real daemon would make that a test of git, a real repository
// and two live agents as well. This serves the handful of reads the panels make
// and nothing else, so a failure is a failure of the app.
import http from 'node:http'
import { AddressInfo } from 'node:net'

import { desktopStub, type DesktopStub } from './desktop-stub.ts'
import type { Commit, CommitFile, FileEntry, GitStatus, GrepMatch, Session, TouchedFile, Worktree } from '../src/shared/models.ts'

/** The directory both sessions run in — the whole point, see session-state.spec.ts. */
export const REPO = '/repo'
export const OTHER_WORKTREE = '/repo-hotfix'

export const ALPHA = 's-alpha'
export const BETA = 's-beta'

export interface StubDaemon {
  url: string
  /** Pushes one SSE frame to every connected client, as the daemon would. */
  emit(type: string, data: unknown): void
  /** Replaces what `/api/file` answers for a path, and its mod time with it. */
  setFile(path: string, content: string): void
  /**
   * Changes a session's status in the list this daemon serves.
   *
   * A `session_status` event alone is not enough: the client patches the cache
   * from the payload and then refetches behind it, so a list still answering
   * "idle" puts the old status straight back. The event says it moved; this is
   * what makes it stay moved.
   */
  setStatus(sessionId: string, status: string): void
  /**
   * How many times `/api/file` has been asked for a path.
   *
   * The way to wait for the app to have *finished* thinking about an event when
   * the right outcome is that nothing changes. Asserting an absence on its own
   * passes before the event has even crossed the socket.
   */
  reads(path: string): number
  /**
   * How many times the content search has been run.
   *
   * A refetch of a search nobody re-typed asks the same question and gets the
   * same answer, so it leaves no mark on the results. Counting the asking is
   * how a test knows the refetch it provoked has happened at all.
   */
  greps(): number
  /**
   * What the app asked the daemon to do, in the order it asked.
   *
   * A session with files on its first prompt is two calls in one order —
   * upload, then create — because the create has to carry the paths the upload
   * decided. Nothing on screen shows the order, so the record of what arrived
   * is the only thing that can.
   */
  writes(): DaemonWrite[]
  /**
   * The query string of every content search, in order. A toggle that reruns
   * the search shows up here as a second search with the new flag, which is
   * the only evidence of it when the stub's answer does not change.
   */
  grepQueries(): URLSearchParams[]
  /** How many raw reads were answered 304, with no body. */
  notModified(): number
  /**
   * How many times a folder has been listed. A narrow file event re-lists the
   * folder the file sits in, so this is how a test knows the event has been
   * dealt with when nothing about the open tab should change.
   */
  listings(dir: string): number
  /** Makes a path answer 404, as a file the agent deleted does. */
  setMissing(path: string, missing: boolean): void
  /** The remote desktop routes and the tunnel behind them (spec 66). */
  desktop: DesktopStub
  close(): Promise<void>
}

/** One thing the app asked of the daemon. */
/** Channels the stub is holding, and what was said in them. */
interface StubChannel {
  id: string
  name: string
  members: string[]
  archived: boolean
  messages: StubChannelMessage[]
}

interface StubChannelMessage {
  id: string
  author: string
  from: string
  body: string
  created_at: string
  /** Empty for a message on the spine, else the message it hangs off. */
  thread_root: string
  /** Readers the daemon resolved out of the body, in author form. */
  mentions: string[]
}

const CHANNELS: StubChannel[] = []

/** Whether this daemon pretends to predate channels and 404s the routes. */
let channelsUnsupported = false

/** Back to no channels, for a test that is not about them. */
export function resetChannels(): void {
  CHANNELS.length = 0
}

/**
 * Answers every channel route with 404, as a daemon too old for them does.
 *
 * Set by the `channelsSupported` fixture option and cleared when that daemon
 * closes — not by resetChannels, which runs in a beforeEach, after the option
 * has already decided what this daemon is.
 */
export function setChannelsUnsupported(value: boolean): void {
  channelsUnsupported = value
}

/**
 * Whether this daemon has spec 65's file routes and fields: the raw read, match
 * positions and ranges, `ignored`, and `touched`. Off, it answers the way a
 * daemon from before them does — a 404 with no code for the new routes, and
 * the old shapes everywhere else — which is what the app has to survive.
 */
let fastFiles = true

export function setFastFiles(value: boolean): void {
  fastFiles = value
}

/** What each session's tool calls wrote, as `/touched` reports it. */
const TOUCHED: Record<string, TouchedFile[]> = {}

export function setTouched(sessionId: string, files: TouchedFile[]): void {
  TOUCHED[sessionId] = files
}

/** The working tree's state, as `/api/git/status` reports it for the repo. */
const GIT_CHANGES: Pick<GitStatus, 'staged' | 'unstaged' | 'untracked'> = { staged: [], unstaged: [], untracked: [] }

export function setGitChanges(changes: Partial<Pick<GitStatus, 'staged' | 'unstaged' | 'untracked'>>): void {
  Object.assign(GIT_CHANGES, { staged: [], unstaged: [], untracked: [] }, changes)
}

/** What `/api/git/diff` answers for a file, by its path from the repository top. */
const GIT_DIFFS: Record<string, string> = {}

export function setGitDiff(rel: string, diff: string): void {
  GIT_DIFFS[rel] = diff
}

/** The history the scope picker lists, newest first, and what each commit changed. */
const COMMITS: Commit[] = []
const COMMIT_FILES: Record<string, CommitFile[]> = {}

export function addCommit(commit: { sha: string; subject: string; files: CommitFile[] }): void {
  COMMITS.push({
    sha: commit.sha,
    short: commit.sha.slice(0, 7),
    author: 'dev',
    date: '2026-01-02T00:00:00Z',
    subject: commit.subject,
    files: commit.files.length,
    insertions: commit.files.reduce((sum, file) => sum + file.insertions, 0),
    deletions: commit.files.reduce((sum, file) => sum + file.deletions, 0),
  })
  COMMIT_FILES[commit.sha] = commit.files
}

/** Back to a daemon with nothing touched, a clean tree and no history, for the next test. */
/**
 * Files held as bytes, for the media tests (spec 67): what they hold, what the
 * raw read calls them, and the tree rows that make them visible. Kept apart
 * from the text files, which are strings with a revision.
 */
interface HeldBinary {
  bytes: Buffer
  type: string
  /** Answers a read that does not stream with the daemon's 413, as a file
   *  over its 10 MB limit does. */
  oversize: boolean
}

const BINARIES = new Map<string, HeldBinary>()
const SEEDED_ROWS: { dir: string; path: string }[] = []
const RANGES: string[] = []
const RAW_QUERIES: URLSearchParams[] = []

/** Puts a binary file in the tree, served with Range support. */
export function seedBinary(path: string, bytes: Buffer, type: string, oversize = false): void {
  BINARIES.set(path, { bytes, type, oversize })
  const dir = path.slice(0, path.lastIndexOf('/'))
  const rows = TREES[dir] ?? []
  TREES[dir] = rows
  rows.push({ ...file(dir, path.slice(dir.length + 1)), size: bytes.length })
  SEEDED_ROWS.push({ dir, path })
}

/** Every Range header a raw read of a binary was asked with, in order. */
export function rangesAsked(): string[] {
  return [...RANGES]
}

/** The query string of every raw read of a binary, in order. */
export function rawQueries(): URLSearchParams[] {
  return [...RAW_QUERIES]
}

function resetBinaries(): void {
  for (const { dir, path } of SEEDED_ROWS) {
    TREES[dir] = (TREES[dir] ?? []).filter((entry) => entry.path !== path)
  }
  SEEDED_ROWS.length = 0
  BINARIES.clear()
  RANGES.length = 0
  RAW_QUERIES.length = 0
}

/**
 * Answers a raw read of a binary the way the daemon's http.ServeContent does:
 * the whole file, or one `bytes=` range of it with a 206.
 */
function serveBinary(req: http.IncomingMessage, res: http.ServerResponse, url: URL, held: HeldBinary): void {
  RAW_QUERIES.push(new URLSearchParams(url.searchParams))
  const size = held.bytes.length
  const streams = url.searchParams.get('stream') === '1' || url.searchParams.get('download') === '1'
  if (held.oversize && !streams) {
    const limit = 10 * 1024 * 1024
    res.writeHead(413, { 'Content-Type': 'application/json' })
    res.end(JSON.stringify({ error: 'file_too_large', code: 'too_large', size: limit + size, limit }))
    return
  }
  const headers: Record<string, string> = {
    'Content-Type': held.type,
    'Accept-Ranges': 'bytes',
    ETag: `W/"${size}-1"`,
    'X-Helios-Size': String(size),
    'X-Helios-Encoding': 'binary',
  }
  if (url.searchParams.get('download') === '1') headers['Content-Disposition'] = 'attachment'
  const range = /^bytes=(\d*)-(\d*)$/.exec(req.headers.range ?? '')
  if (!range) {
    res.writeHead(200, { ...headers, 'Content-Length': String(size) })
    res.end(held.bytes)
    return
  }
  RANGES.push(req.headers.range ?? '')
  const start = range[1] ? Number(range[1]) : Math.max(0, size - Number(range[2]))
  const end = range[1] && range[2] ? Math.min(Number(range[2]), size - 1) : size - 1
  if (start >= size || start > end) {
    res.writeHead(416, { 'Content-Range': `bytes */${size}` })
    res.end()
    return
  }
  res.writeHead(206, {
    ...headers,
    'Content-Length': String(end - start + 1),
    'Content-Range': `bytes ${start}-${end}/${size}`,
  })
  res.end(held.bytes.subarray(start, end + 1))
}

export function resetFiles(): void {
  resetBinaries()
  for (const key of Object.keys(TOUCHED)) delete TOUCHED[key]
  for (const key of Object.keys(GIT_DIFFS)) delete GIT_DIFFS[key]
  for (const key of Object.keys(COMMIT_FILES)) delete COMMIT_FILES[key]
  COMMITS.length = 0
  setGitChanges({})
}

export function seedChannel(channel: {
  id: string
  name?: string
  members: string[]
  archived?: boolean
  messages?: { author: string; from: string; body: string; thread_root?: string; mentions?: string[] }[]
}): void {
  CHANNELS.push({
    id: channel.id,
    name: channel.name ?? '',
    members: channel.members,
    archived: channel.archived ?? false,
    messages: (channel.messages ?? []).map((m, at) => ({
      id: `m_${String(at).padStart(12, '0')}`,
      author: m.author,
      from: m.from,
      body: m.body,
      created_at: '2026-01-01T00:00:00Z',
      thread_root: m.thread_root ?? '',
      mentions: m.mentions ?? [],
    })),
  })
}

/** The handle a member answers to, as internal/server/mentions.go derives it. */
function slugOf(title: string): string {
  const filler = new Set(['a', 'an', 'and', 'for', 'from', 'in', 'of', 'on', 'or', 'the', 'to', 'with'])
  const words = title
    .replace(/^\s*\[[^\]]*\]\s*/, '')
    .toLowerCase()
    .split(/[^a-z0-9]+/)
    .filter((word) => word && !filler.has(word))
    .slice(0, 2)
  const slug = words.join('-')
  return slug.length < 3 ? '' : slug
}

export function channelsHeld(): StubChannel[] {
  return CHANNELS.map((one) => ({ ...one, messages: [...one.messages] }))
}

export type DaemonWrite =
  | { kind: 'create'; spec: Record<string, unknown> }
  | { kind: 'upload'; names: string[] }
  | { kind: 'send'; sessionId: string; message: string }
  // What a bulk action issues: one call per session held, so a test can check
  // that all of them went out and none went twice.
  | { kind: 'delete'; sessionId: string }
  // Ending the turn, not the session.
  | { kind: 'stop'; sessionId: string }
  // Branching one. The body is what the dialog decided, which is the only
  // record of whether it sent a branch name or left it to the daemon.
  | { kind: 'fork'; sessionId: string; body: Record<string, unknown> }
  | { kind: 'channel'; name: string; members: string[]; message: string }
  | { kind: 'post'; channelId: string; message: string; threadRoot: string }
  | { kind: 'join'; channelId: string; session: string }
  | { kind: 'archive'; channelId: string; archived: boolean }
  | { kind: 'rename'; channelId: string; name: string }
  | { kind: 'patch'; sessionId: string; patch: Record<string, unknown> }
  // A file saved from the editor.
  | { kind: 'save'; path: string; content: string; baseModTime: string }

/** The session every create in these tests hands back. */
export const CREATED = 's-created'

/** What `/api/file` answers before a test has said otherwise. */
const DEFAULT_CONTENT = 'package main\n'

function session(id: string, title: string): Session {
  return {
    session_id: id,
    source: 'claude',
    cwd: REPO,
    project: 'repo',
    title,
    status: 'idle',
    pinned: false,
    // Both are optional on the wire and absent on a session the daemon has not
    // heard from yet. Set here because the status line draws them, and a bar
    // with two empty slots proves nothing.
    model: 'opus',
    permission_mode: 'default',
    created_at: '2026-01-01T00:00:00Z',
    last_event_at: '2026-01-01T00:00:00Z',
    supports_prompt_queue: true,
    // Warm, so neither session reads as terminated: a terminated one closes its
    // panels for its own reasons and would hide the behaviour under test.
    terminal: `/tmp/helios/${id}.sock`,
  }
}

/**
 * A session whose agent has not written its log yet.
 *
 * Every session looks like this for the first second of its life: the daemon
 * answers the transcript with nothing and no epoch, because the file the agent
 * writes does not exist. What the panel does with that answer afterwards is the
 * point — it used to keep it for ever.
 */
export const GAMMA = 's-gamma'

const SESSIONS = [session(ALPHA, 'Alpha'), session(BETA, 'Beta'), session(GAMMA, 'Gamma')]

/**
 * The sessions the schedule below started, kept out of the ordinary list.
 *
 * One of them has ended, which is what a past run looks like: the daemon
 * terminates a run when its agent stops, so most of this list is terminated and
 * the section has to show them anyway.
 */
export const RUN = 's-run'
export const PAST_RUN = 's-run-past'
const RUNS = [
  session(RUN, 'Nightly run'),
  { ...session(PAST_RUN, 'Last night'), status: 'terminated' as const, terminal: undefined },
]

/** One line per session, each naming itself. */
export const TRANSCRIPT_TEXT: Record<string, string> = {
  [ALPHA]: 'this is the alpha transcript',
  [BETA]: 'this is the beta transcript',
}

/**
 * What each session has written, and a way for a test to add to it.
 *
 * Growing behind the reader's back is the case that matters: the panel has to
 * come back to a session and pick up what arrived while it was away, without
 * printing what it already had.
 */
const EXTRA: Record<string, string[]> = {}

export function appendTranscript(sessionId: string, text: string): void {
  ;(EXTRA[sessionId] ??= []).push(text)
  // The record moves with the log, as it does on a real daemon: last_event_at
  // is the only thing that tells a panel there is more to read.
  const record = [...SESSIONS, ...RUNS].find((s) => s.session_id === sessionId)
  if (record) record.last_event_at = new Date().toISOString()
}

/** Back to how each test expects to find the daemon. */
export function resetTranscripts(): void {
  for (const key of Object.keys(EXTRA)) delete EXTRA[key]
  for (const key of Object.keys(TOOL_CALLS)) delete TOOL_CALLS[key]
  for (const record of [...SESSIONS, ...RUNS]) {
    record.last_event_at = '2026-01-01T00:00:00Z'
    delete record.forked_from
    delete record.forked_at
    delete record.fork_count
    delete record.root_session_id
    if (record.session_id === PAST_RUN) continue
    record.status = 'idle'
    record.terminal = `/tmp/helios/${record.session_id}.sock`
  }
}

/**
 * Makes one session a fork of another, the way the daemon reports a branch.
 *
 * The parent's count is set here rather than derived, because the daemon
 * derives it from the whole table and the stub has no table — a client that
 * only counted the rows in front of it would disagree with a real daemon the
 * moment a filter hid one.
 */
export function forkSessionFrom(childId: string, parentId: string, forkedAt = '2026-01-01T01:00:00Z'): void {
  const all = [...SESSIONS, ...RUNS]
  const child = all.find((s) => s.session_id === childId)
  const parent = all.find((s) => s.session_id === parentId)
  if (!child || !parent) return
  child.forked_from = parentId
  child.forked_at = forkedAt
  child.fork_workspace = 'worktree'
  child.root_session_id = parent.root_session_id ?? parentId
  parent.root_session_id = parent.root_session_id ?? parentId

  // Counted from the records rather than incremented. SESSIONS is a module
  // constant shared by every test in the worker, so a += here would carry one
  // test's forks into the next one's count.
  for (const record of all) {
    record.fork_count = all.filter((s) => s.forked_from === record.session_id).length
  }
}

/**
 * Moves a session the way the daemon does before it announces it.
 *
 * A stub that only pushed the event would have the refetch behind it put the
 * old status straight back, which is not a failure any daemon can produce.
 */
export function setSessionStatus(sessionId: string, status: Session['status']): void {
  const record = [...SESSIONS, ...RUNS].find((s) => s.session_id === sessionId)
  if (!record) return
  record.status = status
  if (status === 'terminated') delete record.terminal
}

/**
 * Wakes every connected client, the way a status change does.
 *
 * The type rides in the SSE event name and the payload in data, which is the
 * shape the daemon writes (internal/server/sse.go:85) and the only one the
 * client reads a session id out of.
 */
export function pushEvent(type: string, data: Record<string, unknown>): void {
  for (const stream of openStreams) {
    stream.write(`event: ${type}\ndata: ${JSON.stringify(data)}\n\n`)
  }
}

// Held outside startDaemon so a test can push an event without a handle.
const openStreams = new Set<http.ServerResponse>()

/**
 * The tool calls a transcript holds, for the tests about how a call is drawn.
 *
 * Only on the session that asks for them: every other spec counts the messages
 * in the panel it opened, and two extra rows everywhere would be two extra
 * rows those tests never asked for.
 */
export const TOOL_CALLS: Record<string, { tool: string; summary: string; input: Record<string, unknown> }[]> = {}

export function withToolCalls(
  sessionId: string,
  calls: { tool: string; summary: string; input: Record<string, unknown> }[],
): void {
  TOOL_CALLS[sessionId] = calls
}

/** One more call, as the agent making one looks to a panel that is watching. */
export function addToolCall(
  sessionId: string,
  call: { tool: string; summary: string; input: Record<string, unknown> },
): void {
  ;(TOOL_CALLS[sessionId] ??= []).push(call)
  const record = [...SESSIONS, ...RUNS].find((s) => s.session_id === sessionId)
  if (record) record.last_event_at = new Date().toISOString()
}

interface StubMessage {
  seq: number
  role: string
  timestamp: string
  content?: string
  tool?: string
  summary?: string
  success?: boolean
  metadata?: Record<string, unknown>
}

function transcriptFor(id: string): StubMessage[] {
  const first = TRANSCRIPT_TEXT[id]
  const all = first === undefined ? (EXTRA[id] ?? []) : [first, ...(EXTRA[id] ?? [])]
  const said = all.map((content, seq) => ({
    seq,
    role: 'assistant',
    content,
    timestamp: '2026-01-01T00:00:00Z',
  }))
  // A call and its result, as the daemon reports them: the result carries no
  // output of its own, only whether it worked.
  const called = (TOOL_CALLS[id] ?? []).flatMap((call, at) => [
    {
      seq: said.length + at * 2,
      role: 'tool_use',
      tool: call.tool,
      summary: call.summary,
      metadata: call.input,
      timestamp: '2026-01-01T00:00:00Z',
    },
    {
      seq: said.length + at * 2 + 1,
      role: 'tool_result',
      tool: call.tool,
      success: true,
      timestamp: '2026-01-01T00:00:00Z',
    },
  ])
  return [...said, ...called]
}

/** One schedule, so the schedules list has something in it to switch to. */
const SCHEDULES = [
  {
    id: 'sched-1',
    name: 'nightly-sweep',
    kind: 'timer',
    enabled: true,
    cron: '0 2 * * *',
    mode: 'new',
    prompt: 'sweep the dependency updates',
    cwd: REPO,
    next_run_at: '2030-01-01T02:00:00Z',
    fail_streak: 0,
    fires_today: 0,
    created_at: '2026-01-01T00:00:00Z',
  },
]

const WORKTREES: Worktree[] = [
  {
    path: REPO,
    branch: 'main',
    is_main: true,
    detached: false,
    locked: false,
    ahead: 0,
    behind: 0,
    dirty: 0,
    date: '2026-01-02T00:00:00Z',
  },
  {
    path: OTHER_WORKTREE,
    branch: 'hotfix',
    is_main: false,
    detached: false,
    locked: false,
    ahead: 1,
    behind: 0,
    dirty: 2,
    date: '2026-01-03T00:00:00Z',
  },
]

/**
 * Home, and the one directory under it with anything in it.
 *
 * The new-session picker completes a typed path against the disk, so the roots
 * it can be sitting in have to answer with directories and not only with the
 * flat list of files: `~/` for a picker with no directory picked, and `/repo`
 * for one set to a session's.
 */
export const HOME = '/home/dev'
export const WORKSPACE = `${HOME}/workspace`

/** One file per worktree, named after it, so a wrong root is visible on sight. */
const TREES: Record<string, FileEntry[]> = {
  [REPO]: [
    dir(REPO, 'build'),
    dir(REPO, 'desktop'),
    dir(REPO, 'docs'),
    file(REPO, 'main.go'),
    file(REPO, 'README.md'),
  ],
  // Two `index.ts` in different folders, for the tabs that must tell them apart.
  [`${REPO}/desktop`]: [dir(`${REPO}/desktop`, 'src'), file(`${REPO}/desktop`, 'index.ts')],
  [`${REPO}/desktop/src`]: [file(`${REPO}/desktop/src`, 'app.tsx'), file(`${REPO}/desktop/src`, 'index.ts')],
  [`${REPO}/docs`]: [dir(`${REPO}/docs`, 'many'), file(`${REPO}/docs`, 'guide.md')],
  // Enough rows that a tree drawing all of them would be the bug.
  [`${REPO}/docs/many`]: Array.from({ length: 400 }, (_, at) =>
    file(`${REPO}/docs/many`, `note-${String(at).padStart(3, '0')}.md`),
  ),
  [`${REPO}/build`]: [file(`${REPO}/build`, 'helios')],
  [OTHER_WORKTREE]: [file(OTHER_WORKTREE, 'hotfix.go')],
  [HOME]: [dir(HOME, 'workspace'), dir(HOME, 'worktrees'), dir(HOME, '.config'), file(HOME, 'notes.md')],
  [WORKSPACE]: [dir(WORKSPACE, 'acme-api'), dir(WORKSPACE, 'acme-web')],
}

function file(root: string, name: string): FileEntry {
  return { name, path: `${root}/${name}`, is_dir: false, size: 12, mod_time: '2026-01-01T00:00:00Z' }
}

function dir(root: string, name: string): FileEntry {
  return { ...file(root, name), is_dir: true, size: 0 }
}

/** Every file under a root, relative to it, as the daemon's index holds them. */
function indexOf(root: string): { path: string; rel: string }[] {
  const out: { path: string; rel: string }[] = []
  const walk = (dir: string): void => {
    for (const entry of TREES[dir] ?? []) {
      if (entry.is_dir) walk(entry.path)
      else out.push({ path: entry.path, rel: entry.path.slice(root.length + 1) })
    }
  }
  walk(root)
  return out
}

/**
 * Quick open's fuzzy match, simply: every query character in order, case
 * folded, with the offsets it matched at. Shorter paths first, as the daemon's
 * ranking tends to put them.
 */
function searchMatches(root: string, query: string): { path: string; rel: string; score: number; positions?: number[] }[] {
  const needle = query.toLowerCase()
  const out: { path: string; rel: string; score: number; positions?: number[] }[] = []
  for (const { path, rel } of indexOf(root)) {
    const hay = rel.toLowerCase()
    const positions: number[] = []
    let from = 0
    for (const char of needle) {
      const at = hay.indexOf(char, from)
      if (at === -1) break
      positions.push(at)
      from = at + 1
    }
    if (positions.length !== needle.length) continue
    out.push({ path, rel, score: 1000 - rel.length, ...(fastFiles ? { positions } : {}) })
  }
  return out.sort((a, b) => b.score - a.score || a.rel.localeCompare(b.rel)).slice(0, 50)
}

/** A weak validator from the bytes, standing in for the daemon's size and mtime. */
function etagOf(content: string): string {
  let hash = 0
  for (let i = 0; i < content.length; i++) hash = (Math.imul(hash, 31) + content.charCodeAt(i)) | 0
  return `W/"${Buffer.byteLength(content)}-${(hash >>> 0).toString(16)}"`
}

/** What the daemon's resolveSafePath does to a path before it reads it. */
function resolveStubPath(asked: string): string {
  const expanded = asked.startsWith('~/') ? `${HOME}/${asked.slice(2)}` : asked
  return expanded.length > 1 ? expanded.replace(/\/+$/, '') : expanded
}

function grepMatches(root: string, query: string): GrepMatch[] {
  const entries = (TREES[root] ?? []).filter((entry) => !entry.is_dir)
  return entries.map((entry, index) => ({
    path: entry.path,
    rel: entry.name,
    line: index + 1,
    column: 1,
    text: `${query} in ${entry.name}`,
    ...(fastFiles ? { ranges: [[0, query.length]] as [number, number][] } : {}),
  }))
}

export async function startDaemon(): Promise<StubDaemon> {
  // Held open so the process can be shut down without waiting for the event
  // stream, which by design never ends on its own.
  // The module's own set, so a test can push an event without holding the
  // handle — `emit` below writes to the same one.
  const streams = openStreams
  // What each path currently holds. A test writes here and then emits, which is
  // the order the real daemon works in: the sweep reads the disk, then speaks.
  const contents = new Map<string, string>()
  // Bumped on every write so a changed file reports a changed mod time, as a
  // real one would. The app must not need it — it compares bytes — and that is
  // worth having true here so the test cannot pass for the wrong reason.
  let revision = 0
  const readCount = new Map<string, number>()
  let grepCount = 0
  const grepAsked: URLSearchParams[] = []
  let notModified = 0
  const missing = new Set<string>()
  const listCount = new Map<string, number>()
  // Per daemon, not on the fixtures: SESSIONS is a module constant shared by
  // every test in the worker, and one test leaving a session busy would be the
  // next test's starting state.
  const statuses = new Map<string, string>()
  const statusOf = (one: Session): Session => {
    const status = statuses.get(one.session_id)
    return status === undefined ? one : { ...one, status: status as Session['status'] }
  }

  const held = (target: string): FileAnswer => {
    readCount.set(target, (readCount.get(target) ?? 0) + 1)
    return {
      content: contents.get(target) ?? DEFAULT_CONTENT,
      modTime: `2026-01-01T00:00:${String(revision).padStart(2, '0')}Z`,
    }
  }

  const writes: DaemonWrite[] = []

  const broadcast = (type: string, data: unknown): void => {
    const frame = `event: ${type}\ndata: ${JSON.stringify(data)}\n\n`
    for (const stream of streams) stream.write(frame)
  }
  const desktop = desktopStub(broadcast)

  const server = http.createServer((req, res) => {
    const url = new URL(req.url ?? '/', 'http://127.0.0.1')
    const path = url.pathname
    const q = (name: string): string => url.searchParams.get(name) ?? ''

    if (path.startsWith('/api/desktop') && desktop.handle(req, res, path)) return

    // A daemon older than channels has no such route at all. The app has to
    // cope, because one out-of-date machine in the sidebar must not break the
    // mode on the others.
    if (channelsUnsupported && path.startsWith('/api/channels')) {
      res.writeHead(404, { 'Content-Type': 'application/json' })
      res.end(JSON.stringify({ error: 'Not Found', message: 'no such route' }))
      return
    }

    if (path === '/api/events') {
      res.writeHead(200, { 'Content-Type': 'text/event-stream', 'Cache-Control': 'no-cache' })
      res.write(': open\n\n')
      streams.add(res)
      req.on('close', () => streams.delete(res))
      return
    }

    if (req.method === 'DELETE' && path.startsWith('/api/sessions/')) {
      writes.push({ kind: 'delete', sessionId: path.slice('/api/sessions/'.length) })
      res.setHeader('Content-Type', 'application/json')
      res.end(JSON.stringify({ success: true }))
      return
    }

    if (req.method === 'PATCH' && path.startsWith('/api/sessions/')) {
      const chunks: Buffer[] = []
      req.on('data', (chunk: Buffer) => chunks.push(chunk))
      req.on('end', () => {
        writes.push({
          kind: 'patch',
          sessionId: path.slice('/api/sessions/'.length),
          patch: JSON.parse(Buffer.concat(chunks).toString() || '{}') as Record<string, unknown>,
        })
        res.setHeader('Content-Type', 'application/json')
        res.end(JSON.stringify({ success: true }))
      })
      return
    }

    if (req.method === 'POST' && written(path)) {
      const chunks: Buffer[] = []
      req.on('data', (chunk: Buffer) => chunks.push(chunk))
      req.on('end', () => {
        res.setHeader('Content-Type', 'application/json')
        res.end(JSON.stringify(record(writes, path, Buffer.concat(chunks))))
      })
      return
    }

    // The raw read: bytes, an ETag, and a 304 when the caller already holds
    // them. A daemon from before the route answers 404 with no code, which is
    // how the app tells "no such route" from "no such file".
    if (path === '/api/file/raw') {
      const target = q('path')
      if (!fastFiles) {
        res.writeHead(404, { 'Content-Type': 'text/plain' })
        res.end('404 page not found')
        return
      }
      const binary = BINARIES.get(target)
      if (binary) {
        serveBinary(req, res, url, binary)
        return
      }
      if (missing.has(target)) {
        readCount.set(target, (readCount.get(target) ?? 0) + 1)
        res.writeHead(404, { 'Content-Type': 'application/json' })
        res.end(JSON.stringify({ error: 'no such file', code: 'not_found' }))
        return
      }
      const { content, modTime } = held(target)
      const etag = etagOf(content)
      const headers = {
        ETag: etag,
        'X-Helios-Mod-Time': modTime,
        'X-Helios-Size': String(Buffer.byteLength(content)),
        'X-Helios-Encoding': 'utf8',
        'Cache-Control': 'no-cache',
      }
      if (req.headers['if-none-match'] === etag) {
        notModified += 1
        res.writeHead(304, headers)
        res.end()
        return
      }
      res.writeHead(200, { ...headers, 'Content-Type': 'text/plain; charset=utf-8' })
      res.end(content)
      return
    }

    if (!fastFiles && path.startsWith('/api/sessions/') && path.endsWith('/touched')) {
      res.writeHead(404, { 'Content-Type': 'text/plain' })
      res.end('404 page not found')
      return
    }

    if (req.method === 'PUT' && path === '/api/file') {
      const chunks: Buffer[] = []
      req.on('data', (chunk: Buffer) => chunks.push(chunk))
      req.on('end', () => {
        const body = JSON.parse(Buffer.concat(chunks).toString() || '{}') as {
          path?: string
          content?: string
          base_mod_time?: string
        }
        const target = body.path ?? ''
        writes.push({ kind: 'save', path: target, content: body.content ?? '', baseModTime: body.base_mod_time ?? '' })
        contents.set(target, body.content ?? '')
        revision += 1
        const { content, modTime } = held(target)
        res.setHeader('Content-Type', 'application/json')
        res.end(JSON.stringify({ path: target, size: content.length, mod_time: modTime, etag: etagOf(content) }))
      })
      return
    }

    if (path === '/api/files') listCount.set(q('path'), (listCount.get(q('path')) ?? 0) + 1)
    if (path === '/api/files/grep') {
      grepCount += 1
      grepAsked.push(new URLSearchParams(url.searchParams))
    }
    res.setHeader('Content-Type', 'application/json')
    res.end(JSON.stringify(answer(path, q, held, statusOf)))
  })

  server.on('upgrade', desktop.upgrade)
  await new Promise<void>((resolve) => server.listen(0, '127.0.0.1', resolve))
  const { port } = server.address() as AddressInfo

  return {
    url: `http://127.0.0.1:${port}`,
    emit: broadcast,
    reads: (target) => readCount.get(target) ?? 0,
    greps: () => grepCount,
    grepQueries: () => [...grepAsked],
    notModified: () => notModified,
    listings: (target) => listCount.get(target) ?? 0,
    setMissing: (target, gone) => {
      if (gone) missing.add(target)
      else missing.delete(target)
    },
    writes: () => [...writes],
    setFile: (target, content) => {
      contents.set(target, content)
      revision += 1
    },
    setStatus: (sessionId, status) => statuses.set(sessionId, status),
    desktop: desktop.stub,
    close: () =>
      new Promise<void>((resolve) => {
        desktop.close()
        for (const stream of streams) stream.end()
        server.close(() => resolve())
      }),
  }
}

/** The calls that start a session and give it its first turn. */
function written(path: string): boolean {
  return (
    path === '/api/sessions' ||
    path === '/api/uploads' ||
    path.endsWith('/send') ||
    path.endsWith('/stop') ||
    path.endsWith('/fork') ||
    path === '/api/channels' ||
    (path.startsWith('/api/channels/') &&
      (path.endsWith('/messages') ||
        path.endsWith('/members') ||
        path.endsWith('/archive') ||
        path.endsWith('/rename')))
  )
}

/**
 * Takes down what the app asked for, and answers as the daemon would.
 *
 * The upload is multipart, and a stub has no business parsing it properly: the
 * filenames are what a test asserts on, and they are in the part headers.
 */
function record(writes: DaemonWrite[], path: string, body: Buffer): unknown {
  if (path === '/api/sessions') {
    writes.push({ kind: 'create', spec: JSON.parse(body.toString() || '{}') })
    return { success: true, session_id: CREATED, terminal: `/tmp/helios/${CREATED}.sock`, cwd: REPO }
  }

  if (path.endsWith('/fork')) {
    const sessionId = path.slice('/api/sessions/'.length, -'/fork'.length)
    writes.push({ kind: 'fork', sessionId, body: JSON.parse(body.toString() || '{}') })
    return {
      success: true,
      session_id: CREATED,
      terminal: `/tmp/helios/${CREATED}.sock`,
      cwd: OTHER_WORKTREE,
      forked_from: sessionId,
      fork_workspace: 'worktree',
      warnings: null,
    }
  }

  if (path === '/api/channels') {
    const spec = JSON.parse(body.toString() || '{}') as {
      name?: string
      members?: string[]
      message?: string
    }
    const members = spec.members ?? []
    writes.push({
      kind: 'channel',
      name: spec.name ?? '',
      members,
      message: spec.message ?? '',
    })
    // The rule the daemon applies: an unnamed channel is its members, so the
    // same set gives the same conversation back rather than a second one.
    const same = (a: string[], b: string[]): boolean =>
      a.length === b.length && [...a].sort().join() === [...b].sort().join()
    // A closed channel is skipped: archiving says the conversation is over,
    // and handing it back would reopen it behind the caller's back.
    const existing = spec.name
      ? undefined
      : CHANNELS.find((one) => !one.name && !one.archived && same(one.members, members))
    if (existing) return { channel: existing, existing: true }

    const channel: StubChannel = {
      id: `ch_${CHANNELS.length + 1}`,
      name: spec.name ?? '',
      members,
      archived: false,
      messages: [],
    }
    if (spec.message) {
      channel.messages.push({
        id: 'm_000000000000',
        author: 'user',
        from: 'user',
        body: spec.message,
        created_at: '2026-01-01T00:00:00Z',
        thread_root: '',
        mentions: [],
      })
    }
    CHANNELS.push(channel)
    return { channel, existing: false }
  }

  if (path.startsWith('/api/channels/') && path.endsWith('/members')) {
    const id = path.slice('/api/channels/'.length, -'/members'.length)
    const { session } = JSON.parse(body.toString() || '{}') as { session?: string }
    writes.push({ kind: 'join', channelId: id, session: session ?? '' })
    const channel = CHANNELS.find((one) => one.id === id)
    const added = Boolean(channel && session && !channel.members.includes(session))
    if (added && channel && session) channel.members.push(session)
    return { success: true, added }
  }

  if (path.startsWith('/api/channels/') && path.endsWith('/rename')) {
    const id = path.slice('/api/channels/'.length, -'/rename'.length)
    const { name } = JSON.parse(body.toString() || '{}') as { name?: string }
    writes.push({ kind: 'rename', channelId: id, name: name ?? '' })
    const channel = CHANNELS.find((one) => one.id === id)
    if (channel) channel.name = (name ?? '').trim()
    return { success: true, name: (name ?? '').trim() }
  }

  if (path.startsWith('/api/channels/') && path.endsWith('/archive')) {
    const id = path.slice('/api/channels/'.length, -'/archive'.length)
    const { archived } = JSON.parse(body.toString() || '{}') as { archived?: boolean }
    writes.push({ kind: 'archive', channelId: id, archived: Boolean(archived) })
    const channel = CHANNELS.find((one) => one.id === id)
    if (channel) channel.archived = Boolean(archived)
    return { success: true, archived: Boolean(archived) }
  }

  if (path.startsWith('/api/channels/') && path.endsWith('/messages')) {
    const id = path.slice('/api/channels/'.length, -'/messages'.length)
    const { message, thread_root: threadRoot } = JSON.parse(body.toString() || '{}') as {
      message?: string
      thread_root?: string
    }
    writes.push({ kind: 'post', channelId: id, message: message ?? '', threadRoot: threadRoot ?? '' })
    const channel = CHANNELS.find((one) => one.id === id)
    if (channel) {
      channel.messages.push({
        id: `m_${String(channel.messages.length).padStart(12, '0')}`,
        author: 'user',
        from: 'user',
        body: message ?? '',
        created_at: '2026-01-01T00:00:00Z',
        thread_root: threadRoot ?? '',
        mentions: [],
      })
    }
    return { success: true }
  }

  if (path.endsWith('/send')) {
    const id = path.slice('/api/sessions/'.length, path.lastIndexOf('/'))
    const { message } = JSON.parse(body.toString() || '{}')
    writes.push({ kind: 'send', sessionId: id, message: String(message ?? '') })
    return { success: true }
  }

  if (path.endsWith('/stop')) {
    writes.push({
      kind: 'stop',
      sessionId: path.slice('/api/sessions/'.length, path.lastIndexOf('/')),
    })
    return { success: true }
  }

  const names = [...body.toString('latin1').matchAll(/filename="([^"]*)"/g)].map((m) => m[1] ?? '')
  writes.push({ kind: 'upload', names })
  // Prefixed as the daemon prefixes them, so a test cannot pass by assuming
  // the path is the name the file was picked under.
  return {
    files: names.map((name, at) => ({
      name,
      path: `${HOME}/.helios/uploads/a1b2c3d4e5f${at}-${name}`,
      size: 1,
    })),
  }
}

/**
 * Every read a panel makes, and an empty object for the rest.
 *
 * The fallback is deliberate: the app asks for more than these tests care
 * about — settings, providers, notifications — and an empty answer is enough
 * for all of it. A 404 would put an error where a panel should be.
 */
interface FileAnswer {
  content: string
  modTime: string
}

function answer(
  path: string,
  q: (name: string) => string,
  held: (target: string) => FileAnswer,
  statusOf: (session: Session) => Session,
): unknown {
  switch (path) {
    case '/api/health':
      // The version the Hosts pane reads. Older than nothing in particular:
      // the suite pins the release list to empty, so nothing is behind.
      return { ok: true, version: '9.9.9' }
    case '/api/sessions': {
      // Three lists off one route, as the daemon serves them: the ordinary one,
      // everything a schedule started, and one schedule's runs.
      const jobs = q('filter') === 'jobs' || q('schedule_id') !== ''
      return {
        sessions: (jobs ? RUNS : SESSIONS).map(statusOf),
        host: { warm: 2, warm_rss: 0, budget: 8, load: 0.1, memory_used: 1, memory_total: 8 },
      }
    }
    case '/api/sessions/directories':
      return { directories: [{ cwd: REPO, project: 'repo', session_count: 2, active_count: 2 }] }
    case '/api/git/worktrees':
      return { worktrees: WORKTREES }
    case '/api/git/status': {
      const repo = q('path') === OTHER_WORKTREE ? OTHER_WORKTREE : REPO
      const changes = repo === REPO ? GIT_CHANGES : { staged: [], unstaged: [], untracked: [] }
      return {
        root: repo === REPO && q('path').startsWith(REPO) ? REPO : q('path'),
        branch: repo === OTHER_WORKTREE ? 'hotfix' : 'main',
        dirty: changes.staged.length + changes.unstaged.length + changes.untracked.length > 0,
        ahead: 0,
        behind: 0,
        ...changes,
      }
    }
    case '/api/git/log':
      // No base branch: the Changes mode then opens on the working tree, which
      // is the view most of these tests drive. The commits are whatever a test
      // added, for the scope picker to list.
      return { root: q('path'), branch: 'main', base: '', scope: 'all', commits: COMMITS, has_more: false }
    case '/api/git/diff':
      return { file: q('file'), language: '', diff: GIT_DIFFS[q('file')] ?? '', stat: '' }
    case '/api/git/changes': {
      const files = COMMIT_FILES[q('to')] ?? []
      const commit = COMMITS.find((one) => one.sha === q('to'))
      return {
        from: q('from') || `${q('to')}^`,
        to: q('to'),
        single: !q('from'),
        subject: commit?.subject,
        author: commit?.author,
        date: commit?.date,
        files,
        insertions: files.reduce((sum, file) => sum + file.insertions, 0),
        deletions: files.reduce((sum, file) => sum + file.deletions, 0),
        truncated: false,
      }
    }
    case '/api/files': {
      // `~/` is expanded before the listing is read, and the answer says which
      // directory it turned out to be (internal/server/files.go).
      const root = resolveStubPath(q('path'))
      // `ignored` only from a daemon that knows it, and only on what git
      // ignores: the build output.
      const entries = (TREES[root] ?? []).map((entry) =>
        fastFiles ? { ...entry, ignored: entry.path === `${REPO}/build` || entry.path.startsWith(`${REPO}/build/`) } : entry,
      )
      return { path: root, entries }
    }
    case '/api/file': {
      const { content, modTime } = held(q('path'))
      return { path: q('path'), size: content.length, mod_time: modTime, content }
    }
    case '/api/files/grep':
      return { root: q('path'), matches: grepMatches(q('path'), q('q')), scanned: 2, truncated: false }
    case '/api/files/search': {
      const matches = searchMatches(q('path'), q('q'))
      return { root: q('path'), resolved_from: 'query', matches, scanned: matches.length, truncated: false }
    }
    case '/api/schedules':
      return { schedules: SCHEDULES }
    case '/api/channels':
      return {
        channels: CHANNELS.map((channel) => ({
          id: channel.id,
          name: channel.name,
          members: channel.members,
          // The daemon resolves a session's title for its clients, so the stub
          // does too: a client showing ids would be a client under test that
          // never sees what the real one shows.
          titles: Object.fromEntries(
            channel.members.map((id) => [id, SESSIONS.find((s) => s.session_id === id)?.title ?? id]),
          ),
          slugs: Object.fromEntries(
            channel.members.map((id) => [
              id,
              slugOf(SESSIONS.find((s) => s.session_id === id)?.title ?? '') || id.slice(0, 8),
            ]),
          ),
          created_by: 'user',
          created_at: '2026-01-01T00:00:00Z',
          unread: 0,
          mentions: channel.messages.filter((m) => m.mentions.includes('user')).length,
          archived: channel.archived,
        })),
      }
    // What the new-schedule form offers: a schedule runs unattended, so the
    // model and the permission mode are picked rather than guessed.
    default:
      break
  }

  if (path.startsWith('/api/channels/') && path.includes('/threads/')) {
    const id = path.slice('/api/channels/'.length, path.indexOf('/threads/'))
    const root = path.slice(path.indexOf('/threads/') + '/threads/'.length)
    const held = CHANNELS.find((one) => one.id === id)?.messages ?? []
    return { root, messages: held.filter((m) => m.id === root || m.thread_root === root) }
  }

  switch (path) {
    case '/api/providers':
      return {
        providers: [
          { id: 'claude', name: 'Claude', permission_modes: ['default', 'bypassPermissions'] },
        ],
      }
    case '/api/providers/claude/models':
      return { models: [{ id: 'opus', name: 'Opus' }, { id: 'sonnet', name: 'Sonnet' }] }
    default:
      // A transcript that says which session it belongs to, which is the whole
      // point of the sync test: a panel showing the wrong one is only visible
      // if the two differ. It also answers the delta the panel asks for on the
      // live edge — after_seq — because appending what is already held is how
      // a transcript came to print itself twice.
      // What one session wrote. A daemon from before the route has none.
      if (path.startsWith('/api/sessions/') && path.endsWith('/touched')) {
        const id = path.slice('/api/sessions/'.length, -'/touched'.length)
        return { files: TOUCHED[id] ?? [] }
      }
      // One session by id. A run is not in the ordinary list, so this is the
      // only way the detail panel can find the one the sidebar selected.
      {
        const id = path.slice('/api/sessions/'.length)
        const one = [...SESSIONS, ...RUNS].find((s) => s.session_id === id)
        if (path.startsWith('/api/sessions/') && one) return { session: statusOf(one), pending_permissions: 0 }
      }
      if (path.startsWith('/api/channels/') && path.endsWith('/messages')) {
        const id = path.slice('/api/channels/'.length, -'/messages'.length)
        const held = CHANNELS.find((one) => one.id === id)?.messages ?? []
        return {
          messages: held
            .filter((m) => !m.thread_root)
            .map((m) => {
              const replies = held.filter((r) => r.thread_root === m.id)
              return {
                ...m,
                reply_count: replies.length,
                reply_authors: [...new Set(replies.map((r) => r.from))],
              }
            }),
        }
      }
      if (path.endsWith('/transcript')) {
        const id = path.slice('/api/sessions/'.length, -'/transcript'.length)
        const all = transcriptFor(id)
        const after = q('after_seq')
        const messages = after === '' ? all : all.filter((m) => m.seq > Number(after))
        // Nothing written yet: the daemon takes an early return that carries no
        // epoch at all (internal/server/api.go:446), and a client that treats a
        // missing epoch as "wait for a delta" waits for ever.
        if (all.length === 0) {
          return { messages: [], total: 0, returned: 0, offset: 0, has_more: false }
        }
        return {
          messages,
          total: all.length,
          returned: messages.length,
          offset: 0,
          has_more: false,
          epoch: 'e2e-epoch',
        }
      }
      return {}
  }
}
