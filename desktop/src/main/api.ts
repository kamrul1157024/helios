import type https from 'node:https'

import { signJWT, type DeviceKey } from './keys.ts'
import { fetcherFor, wsAgentFor, type Fetch } from './pin.ts'
import type {
  Channel,
  ChannelMessage,
  CheckResult,
  CommandInfo,
  DesktopState,
  DeviceInfo,
  DirectoryInfo,
  FileContent,
  FileEntry,
  FileSearchResult,
  GitChanges,
  GitDiff,
  GitLog,
  GitStatus,
  GrepResult,
  ModelInfo,
  SessionGroup,
  Notification,
  ProviderInfo,
  RawFile,
  Schedule,
  Session,
  Subagent,
  TerminalInfo,
  TouchedFile,
  TranscriptPage,
  HostStats,
  Worktree,
  WriteResult,
} from '../shared/models.ts'

/** Refresh a little before expiry so a request never races the clock. */
const TOKEN_LIFETIME = 3600
const TOKEN_REFRESH_MARGIN = 300
const REQUEST_TIMEOUT = 15_000
/** Past the daemon's own 45s ceiling, so its answer arrives before we give up. */
const TITLE_TIMEOUT = 60_000
/** An upload carries megabytes over a tunnel; the shared timeout is for JSON. */
const UPLOAD_TIMEOUT = 120_000

/** One file on its way up: the bytes, and what to call them at the far end. */
export interface UploadPart {
  name: string
  type: string
  bytes: Uint8Array<ArrayBuffer>
}

/** Where the daemon put it. The path is what goes on to the agent. */
export interface UploadedFile {
  name: string
  path: string
  size: number
}

export class ApiError extends Error {
  constructor(
    readonly status: number,
    message: string,
    /** The daemon's machine-readable error code, when it sent one. */
    readonly code?: string,
  ) {
    super(message)
    this.name = 'ApiError'
  }
}

/**
 * Authenticated HTTP client for one daemon.
 *
 * Mirrors mobile's ApiClient: cache a signed JWT, and on a 401 invalidate and
 * retry exactly once. One retry, not a loop — a genuinely revoked device would
 * otherwise spin.
 */
export class ApiClient {
  private token: string | null = null
  private tokenExpiry = 0
  /**
   * False once this daemon has shown it predates `/api/file/raw`. Remembered so
   * an old daemon costs one wasted 404, not one per file opened.
   */
  private rawSupported = true
  /** The content search in flight, aborted by the next one. See grepFiles. */
  private grepInFlight: AbortController | null = null

  /** Every request to this host goes through here, so a pinned host is
   *  pinned everywhere (spec 68). */
  readonly fetch: Fetch
  /** For this host's WebSockets; undefined keeps the normal TLS checks. */
  readonly wsAgent: https.Agent | undefined

  constructor(
    public baseUrl: string,
    private key: DeviceKey,
    pin?: string,
  ) {
    this.fetch = fetcherFor(pin)
    this.wsAgent = wsAgentFor(pin)
  }

  setKey(key: DeviceKey): void {
    this.key = key
    this.invalidate()
  }

  invalidate(): void {
    this.token = null
    this.tokenExpiry = 0
  }

  private getToken(): string {
    const now = Math.floor(Date.now() / 1000)
    if (this.token && this.tokenExpiry - TOKEN_REFRESH_MARGIN > now) return this.token
    this.token = signJWT(this.key, TOKEN_LIFETIME)
    this.tokenExpiry = now + TOKEN_LIFETIME
    return this.token
  }

  authHeader(): string {
    return `Bearer ${this.getToken()}`
  }

  async request<T>(
    method: string,
    path: string,
    body?: unknown,
    timeout = REQUEST_TIMEOUT,
    extra: { headers?: Record<string, string>; signal?: AbortSignal } = {},
  ): Promise<T> {
    const response = await this.sendAuthed(method, path, body, timeout, extra)

    if (response.status === 204) return undefined as T

    const text = await response.text()
    const parsed = text ? safeParse(text) : undefined

    if (!response.ok) throw failure(response.status, parsed, `${method} ${path}`)
    return parsed as T
  }

  /** One attempt, and a second with a fresh token if the first was refused. */
  private async sendAuthed(
    method: string,
    path: string,
    body: unknown,
    timeout: number,
    extra: { headers?: Record<string, string>; signal?: AbortSignal },
  ): Promise<Response> {
    let response = await this.send(method, path, body, timeout, extra)
    if (response.status === 401) {
      this.invalidate()
      response = await this.send(method, path, body, timeout, extra)
    }
    return response
  }

  private async send(
    method: string,
    path: string,
    body: unknown,
    timeout: number,
    extra: { headers?: Record<string, string>; signal?: AbortSignal } = {},
  ): Promise<Response> {
    const headers: Record<string, string> = { Authorization: this.authHeader(), ...extra.headers }
    if (body !== undefined) headers['Content-Type'] = 'application/json'
    const deadline = AbortSignal.timeout(timeout)

    try {
      return await this.fetch(`${this.baseUrl}${path}`, {
        method,
        headers,
        body: body === undefined ? undefined : JSON.stringify(body),
        signal: extra.signal ? AbortSignal.any([deadline, extra.signal]) : deadline,
      })
    } catch (err) {
      // Cancelled by a newer request, not lost: a status in the 4xx range is
      // what keeps the renderer's retry policy from asking a third time for an
      // answer nobody is waiting on any more.
      if (extra.signal?.aborted) throw new ApiError(499, 'Superseded by a newer request', 'cancelled')
      throw err
    }
  }

  // ─── Sessions ──────────────────────────────────────────────────────────

  async listSessions(
    params: {
      q?: string
      status?: string
      filter?: string
      cwd?: string
      /** "1" asks the daemon to resolve each session's groups. */
      grouped?: string
      group_key?: string
      /** One schedule's runs. The sidebar's list leaves them out by default. */
      schedule_id?: string
    } = {},
  ): Promise<{ sessions: Session[]; host?: HostStats }> {
    const res = await this.request<{ sessions?: Session[]; host?: HostStats }>(
      'GET',
      `/api/sessions${queryString(params)}`,
    )
    return { sessions: res.sessions ?? [], host: res.host }
  }

  // ─── Channels ──────────────────────────────────────────────────────────

  /**
   * Every channel, the closed ones included.
   *
   * One request rather than two: the sidebar shows both lists at once, and a
   * second query key for the closed ones would be a second cache to keep in
   * step with the first. The renderer separates them.
   */
  async listChannels(): Promise<Channel[]> {
    const res = await this.request<{ channels?: Channel[] }>('GET', '/api/channels?archived=1')
    return res.channels ?? []
  }

  /**
   * Makes one, or opens the one that already holds exactly these sessions.
   *
   * `existing` is what says which happened: an unnamed channel is its members,
   * so asking twice for the same set gives the same conversation rather than a
   * second one nobody can tell apart.
   */
  async createChannel(spec: {
    name?: string
    members: string[]
    message?: string
  }): Promise<{ channel: Channel; existing: boolean }> {
    return this.request<{ channel: Channel; existing: boolean }>('POST', '/api/channels', spec)
  }

  async channelMessages(id: string): Promise<ChannelMessage[]> {
    const res = await this.request<{ messages?: ChannelMessage[] }>(
      'GET',
      `/api/channels/${encodeURIComponent(id)}/messages`,
    )
    return res.messages ?? []
  }

  async postToChannel(id: string, message: string, urgent = false, threadRoot = ''): Promise<void> {
    await this.request('POST', `/api/channels/${encodeURIComponent(id)}/messages`, {
      message,
      urgent,
      thread_root: threadRoot,
    })
  }

  /** One thread: the message it hangs off, then its replies. */
  async channelThread(id: string, root: string): Promise<ChannelMessage[]> {
    const res = await this.request<{ messages?: ChannelMessage[] }>(
      'GET',
      `/api/channels/${encodeURIComponent(id)}/threads/${encodeURIComponent(root)}`,
    )
    return res.messages ?? []
  }

  async addToChannel(id: string, session: string): Promise<void> {
    await this.request('POST', `/api/channels/${encodeURIComponent(id)}/members`, { session })
  }

  /** Changes what a channel is called. Naming an unnamed one also takes it out
   *  of the match by member set — see RenameChannel in the store. */
  async renameChannel(id: string, name: string): Promise<void> {
    await this.request('POST', `/api/channels/${encodeURIComponent(id)}/rename`, { name })
  }

  /** Closes a channel, or reopens it. The daemon refuses everything said in a
   *  closed one, so this is not a filter on the list. */
  async setChannelArchived(id: string, archived: boolean): Promise<void> {
    await this.request('POST', `/api/channels/${encodeURIComponent(id)}/archive`, { archived })
  }

  async deleteChannel(id: string): Promise<void> {
    await this.request('DELETE', `/api/channels/${encodeURIComponent(id)}`)
  }

  // ─── Schedules ─────────────────────────────────────────────────────────

  async listSchedules(): Promise<Schedule[]> {
    const res = await this.request<{ schedules?: Schedule[] }>('GET', '/api/schedules')
    return res.schedules ?? []
  }

  async createSchedule(fields: Partial<Schedule>): Promise<Schedule> {
    const res = await this.request<{ schedule: Schedule }>('POST', '/api/schedules', fields)
    return res.schedule
  }

  async updateSchedule(id: string, fields: Partial<Schedule>): Promise<Schedule> {
    const res = await this.request<{ schedule: Schedule }>(
      'PATCH',
      `/api/schedules/${encodeURIComponent(id)}`,
      fields,
    )
    return res.schedule
  }

  async deleteSchedule(id: string): Promise<void> {
    await this.request('DELETE', `/api/schedules/${encodeURIComponent(id)}`)
  }

  async runSchedule(id: string): Promise<void> {
    await this.request('POST', `/api/schedules/${encodeURIComponent(id)}/run`)
  }

  /** Runs a monitor's check once and reports what it saw, without firing. */
  async checkSchedule(id: string): Promise<CheckResult> {
    return this.request('POST', `/api/schedules/${encodeURIComponent(id)}/check`)
  }

  async scheduleLog(id: string, tail = 200): Promise<string[]> {
    const res = await this.request<{ lines?: string[] }>(
      'GET',
      `/api/schedules/${encodeURIComponent(id)}/log?tail=${tail}`,
    )
    return res.lines ?? []
  }

  // ─── Groups ────────────────────────────────────────────────────────────

  async listGroups(): Promise<SessionGroup[]> {
    const res = await this.request<{ groups?: SessionGroup[] }>('GET', '/api/groups')
    return res.groups ?? []
  }

  async createGroup(name: string, parent = ''): Promise<SessionGroup> {
    return this.request('POST', '/api/groups', { name, parent })
  }

  async moveGroup(key: string, parent: string): Promise<void> {
    await this.request('PATCH', `/api/groups/${encodeURIComponent(key)}`, { parent })
  }

  async renameGroup(key: string, name: string): Promise<void> {
    await this.request('PATCH', `/api/groups/${encodeURIComponent(key)}`, { name })
  }

  async deleteGroup(key: string): Promise<void> {
    await this.request('DELETE', `/api/groups/${encodeURIComponent(key)}`)
  }

  async setGroupOrder(parent: string, order: string[]): Promise<void> {
    await this.request('POST', '/api/groups/order', { parent, order })
  }

  /** Files the session under one group. An empty key unassigns it. */
  async setSessionGroup(id: string, group: string): Promise<void> {
    await this.request('PATCH', `/api/sessions/${encodeURIComponent(id)}`, { group })
  }

  async getSession(id: string): Promise<{ session: Session; pending_permissions: number }> {
    return this.request('GET', `/api/sessions/${encodeURIComponent(id)}`)
  }

  async listDirectories(): Promise<DirectoryInfo[]> {
    const res = await this.request<{ directories?: DirectoryInfo[] }>(
      'GET',
      '/api/sessions/directories',
    )
    return res.directories ?? []
  }

  transcript(id: string, limit = 50, offset = 0): Promise<TranscriptPage> {
    const query = queryString({ limit: String(limit), offset: String(offset) })
    return this.request('GET', `/api/sessions/${encodeURIComponent(id)}/transcript${query}`)
  }

  /**
   * Asks only for what has been written since seq, under the epoch those seq
   * numbers came from. A reply with epoch_changed set is a whole page instead:
   * the transcript is no longer the one being followed.
   */
  transcriptSince(id: string, afterSeq: number, epoch: string, limit = 50): Promise<TranscriptPage> {
    const query = queryString({ after_seq: String(afterSeq), epoch, limit: String(limit) })
    return this.request('GET', `/api/sessions/${encodeURIComponent(id)}/transcript${query}`)
  }

  async subagents(id: string): Promise<Subagent[]> {
    const res = await this.request<{ subagents?: Subagent[] }>(
      'GET',
      `/api/sessions/${encodeURIComponent(id)}/subagents`,
    )
    return res.subagents ?? []
  }

  /**
   * Sends a prompt. A 409 is not a failure but an answer: the session is busy
   * and does not queue, or it is terminated. Callers need the code to say which.
   */
  /** Records that a human is looking at this session. Fire and forget. */
  touchSession(id: string): Promise<unknown> {
    return this.request('POST', `/api/sessions/${encodeURIComponent(id)}/touch`)
  }

  sendPrompt(id: string, message: string): Promise<{ success: boolean; queued?: boolean }> {
    return this.request('POST', `/api/sessions/${encodeURIComponent(id)}/send`, { message })
  }

  /**
   * Stores files on the host and answers with the path of each.
   *
   * The bytes stop here. What reaches the agent is a path, which it opens with
   * its own tools — so an attachment costs the model nothing until it looks.
   *
   * No session id, which is what lets the new-session composer upload before
   * it has one. The daemon keeps them apart with a random prefix on the name
   * rather than a directory per session.
   */
  async uploadFiles(files: UploadPart[]): Promise<UploadedFile[]> {
    const path = '/api/uploads'
    let response = await this.sendForm(path, files)
    if (response.status === 401) {
      this.invalidate()
      response = await this.sendForm(path, files)
    }

    const text = await response.text()
    const parsed = (text ? safeParse(text) : undefined) as
      | { files?: UploadedFile[]; error?: string; message?: string }
      | undefined

    if (!response.ok) {
      throw new ApiError(
        response.status,
        parsed?.message ?? parsed?.error ?? `upload failed with ${response.status}`,
        parsed?.error,
      )
    }
    return parsed?.files ?? []
  }

  /** A form is rebuilt per attempt: a consumed body cannot be sent twice. */
  private sendForm(path: string, files: UploadPart[]): Promise<Response> {
    const form = new FormData()
    for (const file of files) {
      const blob = new Blob([file.bytes], { type: file.type || 'application/octet-stream' })
      form.append('file', blob, file.name)
    }
    // No Content-Type of ours: fetch writes it with the multipart boundary.
    return this.fetch(`${this.baseUrl}${path}`, {
      method: 'POST',
      headers: { Authorization: this.authHeader() },
      body: form,
      signal: AbortSignal.timeout(UPLOAD_TIMEOUT),
    })
  }

  /** The whole arrangement, first id first. See store.SetSessionOrder. */
  setSessionOrder(order: string[]): Promise<unknown> {
    return this.request('POST', '/api/sessions/order', { order })
  }

  stop(id: string): Promise<unknown> {
    return this.request('POST', `/api/sessions/${encodeURIComponent(id)}/stop`)
  }

  terminate(id: string): Promise<unknown> {
    return this.request('POST', `/api/sessions/${encodeURIComponent(id)}/terminate`)
  }

  resume(id: string): Promise<unknown> {
    return this.request('POST', `/api/sessions/${encodeURIComponent(id)}/resume`)
  }

  /**
   * Branches a session: a new one holding this one's whole conversation, and by
   * default a git worktree of its own to work in.
   *
   * An empty body is the ordinary request. `warnings` is how the daemon reports
   * what it had to settle for — a repository that would not take a worktree, or
   * uncommitted work the fork starts without.
   */
  forkSession(
    id: string,
    body: { workspace?: string; branch?: string; prompt?: string; title?: string } = {},
  ): Promise<{
    success: boolean
    session_id: string
    terminal: string
    cwd: string
    forked_from: string
    fork_workspace: string
    warnings?: string[] | null
  }> {
    return this.request('POST', `/api/sessions/${encodeURIComponent(id)}/fork`, body)
  }

  /** Warms a cold session's terminal host and returns its socket path. */
  wake(id: string): Promise<{ success: boolean; terminal: string }> {
    return this.request('POST', `/api/sessions/${encodeURIComponent(id)}/wake`)
  }

  /** Opens a login shell beside the session's agent, in its directory. */
  openShell(sessionId: string): Promise<TerminalInfo> {
    return this.request('POST', `/api/sessions/${encodeURIComponent(sessionId)}/terminals`)
  }

  /** The session's live terminals: its agent first, then its shells. */
  async terminals(sessionId: string): Promise<TerminalInfo[]> {
    const res = await this.request<{ terminals?: TerminalInfo[] }>(
      'GET',
      `/api/sessions/${encodeURIComponent(sessionId)}/terminals`,
    )
    return res.terminals ?? []
  }

  /** Closes a shell. The daemon refuses this for a session's own agent. */
  killTerminal(terminalId: string): Promise<unknown> {
    return this.request('DELETE', `/api/terminals/${encodeURIComponent(terminalId)}`)
  }

  setPermissionMode(id: string, mode: string): Promise<unknown> {
    return this.request('POST', `/api/sessions/${encodeURIComponent(id)}/permission-mode`, { mode })
  }

  /**
   * Waits for the model, which is why it gets its own budget.
   *
   * The daemon answers this one only once the title is written, and the model
   * behind it runs 3-6s on a good day and spikes well past that. Under the
   * shared 15s the desktop gave up first — "operation was aborted due to
   * timeout" — while the daemon carried on and set a title nobody was told
   * about. Longer here than the daemon's own ceiling, so whoever gives up
   * first, it is the side that knows why.
   */
  generateTitle(id: string): Promise<{ success: boolean; title?: string; error?: string }> {
    return this.request('POST', `/api/sessions/${encodeURIComponent(id)}/title/generate`, undefined, TITLE_TIMEOUT)
  }

  patchSession(id: string, patch: Record<string, unknown>): Promise<unknown> {
    return this.request('PATCH', `/api/sessions/${encodeURIComponent(id)}`, patch)
  }

  deleteSession(id: string): Promise<unknown> {
    return this.request('DELETE', `/api/sessions/${encodeURIComponent(id)}`)
  }

  createSession(spec: {
    provider?: string
    prompt?: string
    cwd?: string
    model?: string
    permission_mode?: string
    dangerously_skip_permissions?: boolean
  }): Promise<{ success: boolean; session_id: string; terminal: string; cwd: string }> {
    return this.request('POST', '/api/sessions', spec)
  }

  // ─── Notifications ─────────────────────────────────────────────────────

  async notifications(params: { source?: string; status?: string; type?: string } = {}): Promise<Notification[]> {
    const res = await this.request<{ notifications?: Notification[] }>(
      'GET',
      `/api/notifications${queryString(params)}`,
    )
    return res.notifications ?? []
  }

  /**
   * Answers a notification. The body is passed straight to the provider's
   * action handler (internal/provider/claude/actions.go), so its shape depends
   * on the notification type — {action:'approve'}, {action:'answer', answers},
   * and so on. Typing it further here would only duplicate that dispatch.
   */
  notificationAction(id: string, body: Record<string, unknown>): Promise<{ success: boolean }> {
    return this.request('POST', `/api/notifications/${encodeURIComponent(id)}/action`, body)
  }

  dismissNotification(id: string): Promise<unknown> {
    return this.request('POST', `/api/notifications/${encodeURIComponent(id)}/dismiss`)
  }

  // ─── Git, files ────────────────────────────────────────────────────────

  gitStatus(path: string): Promise<GitStatus> {
    return this.request('GET', `/api/git/status${queryString({ path })}`)
  }

  /**
   * The working-tree diff for a file, or its diff at a revision: `to` alone is
   * that commit against its parent, `from` and `to` together are a range.
   */
  gitDiff(
    path: string,
    file: string,
    at: {
      from?: string
      to?: string
      staged?: boolean
      untracked?: boolean
      /** Compare against where the two revisions parted, as a review does. */
      mergeBase?: boolean
    } = {},
  ): Promise<GitDiff> {
    return this.request(
      'GET',
      `/api/git/diff${queryString({
        path,
        file,
        from: at.from,
        to: at.to,
        staged: at.staged ? 'true' : undefined,
        untracked: at.untracked ? 'true' : undefined,
        merge_base: at.mergeBase ? 'true' : undefined,
      })}`,
    )
  }

  gitLog(path: string, opts: { base?: string; all?: boolean; limit?: number; skip?: number } = {}): Promise<GitLog> {
    return this.request(
      'GET',
      `/api/git/log${queryString({
        path,
        base: opts.base,
        all: opts.all ? 'true' : undefined,
        limit: opts.limit,
        skip: opts.skip,
      })}`,
    )
  }

  gitChanges(path: string, to: string, from?: string, mergeBase?: boolean): Promise<GitChanges> {
    return this.request(
      'GET',
      `/api/git/changes${queryString({ path, to, from, merge_base: mergeBase ? 'true' : undefined })}`,
    )
  }

  async gitWorktrees(path: string): Promise<Worktree[]> {
    const res = await this.request<{ worktrees?: Worktree[] }>('GET', `/api/git/worktrees${queryString({ path })}`)
    return res.worktrees ?? []
  }

  async listFiles(path: string): Promise<{ path: string; entries: FileEntry[] }> {
    const res = await this.request<{ path: string; entries?: FileEntry[] }>(
      'GET',
      `/api/files${queryString({ path })}`,
    )
    return { path: res.path, entries: res.entries ?? [] }
  }

  async reviewedFiles(path: string, base: string): Promise<string[]> {
    const res = await this.request<{ files?: string[] }>(
      'GET',
      `/api/git/reviewed${queryString({ path, base })}`,
    )
    return res.files ?? []
  }

  setReviewed(path: string, base: string, file: string, reviewed: boolean): Promise<unknown> {
    return this.request('POST', '/api/git/reviewed', { path, base, file, reviewed })
  }

  /**
   * Asks for base64 when the file is not text. Opt-in on the daemon's side, so
   * saying nothing here would quietly get a picture back as U+FFFD.
   */
  readFile(path: string): Promise<FileContent> {
    return this.request('GET', `/api/file${queryString({ path, encoding: 'auto' })}`)
  }

  /**
   * The file's bytes, with no JSON around them (spec 65, 2.2).
   *
   * `etag` is what the caller already holds. A match comes back as a 304 with
   * an empty body, after one stat on the daemon and no read at all, which is
   * what makes reopening an unchanged file cost nothing.
   *
   * A daemon from before the route answers its 404 without a `code`, where a
   * missing file on a newer one says `not_found`. That difference is the only
   * way to tell the two apart, so the first one switches this client over to
   * the JSON read for good.
   */
  async readFileRaw(path: string, etag?: string): Promise<RawFile> {
    if (!this.rawSupported) return rawFromJson(await this.readFile(path))
    const response = await this.sendAuthed('GET', `/api/file/raw${queryString({ path })}`, undefined, REQUEST_TIMEOUT, {
      headers: etag ? { 'If-None-Match': etag } : {},
    })
    const header = (name: string): string => response.headers.get(name) ?? ''
    const meta = {
      etag: header('ETag') || etag,
      modTime: header('X-Helios-Mod-Time'),
      size: Number(header('X-Helios-Size')) || 0,
      contentType: header('Content-Type'),
    }
    if (response.status === 304) {
      return { ...meta, status: 304, encoding: 'utf8', body: new ArrayBuffer(0) }
    }
    if (!response.ok) {
      const text = await response.text()
      const parsed = (text ? safeParse(text) : undefined) as { code?: string } | undefined
      if (response.status === 404 && !parsed?.code) {
        this.rawSupported = false
        return rawFromJson(await this.readFile(path))
      }
      throw failure(response.status, parsed, `GET /api/file/raw`)
    }
    const body = await response.arrayBuffer()
    const encoding = header('X-Helios-Encoding') === 'binary' ? 'binary' : 'utf8'
    return { ...meta, status: 200, encoding, size: meta.size || body.byteLength, body }
  }

  /**
   * A raw read left as a stream, for media and downloads (spec 67).
   *
   * No deadline: a video plays for as long as it plays, and a download over a
   * tunnel can take minutes. The caller's signal is what ends it. `stream=1`
   * tells the daemon this caller does not hold the whole body in memory, which
   * is what lifts its 10 MB limit.
   */
  async openRaw(
    path: string,
    opts: { download?: boolean; headers?: Record<string, string>; signal?: AbortSignal } = {},
  ): Promise<Response> {
    const query = queryString({ path, stream: '1', download: opts.download ? '1' : undefined })
    const attempt = (): Promise<Response> =>
      this.fetch(`${this.baseUrl}/api/file/raw${query}`, {
        headers: { Authorization: this.authHeader(), ...opts.headers },
        signal: opts.signal,
      })
    let response = await attempt()
    if (response.status === 401) {
      this.invalidate()
      response = await attempt()
    }
    return response
  }

  /** The error a refused raw stream becomes, read off its JSON body. */
  async rawFailure(response: Response): Promise<ApiError> {
    const text = await response.text()
    return failure(response.status, text ? safeParse(text) : undefined, 'GET /api/file/raw')
  }

  searchFiles(path: string, q: string, limit?: number): Promise<FileSearchResult> {
    const query = queryString({ path, q, limit: limit ? String(limit) : undefined })
    return this.request('GET', `/api/files/search${query}`)
  }

  /**
   * Content search. Each call aborts the one before it.
   *
   * The panel searches as the user types, so the search that was running a
   * keystroke ago is one nobody will read. Aborting the fetch closes the
   * request, and the daemon kills ripgrep when the request's context ends —
   * so a stale search stops costing a core as well as a round trip.
   */
  async grepFiles(
    path: string,
    q: string,
    opts: { regex?: boolean; caseSensitive?: boolean; word?: boolean; glob?: string; limit?: number } = {},
  ): Promise<GrepResult> {
    this.grepInFlight?.abort()
    const controller = new AbortController()
    this.grepInFlight = controller
    const query = queryString({
      path,
      q,
      regex: opts.regex ? 'true' : undefined,
      case: opts.caseSensitive ? 'true' : undefined,
      word: opts.word ? '1' : undefined,
      glob: opts.glob?.trim() || undefined,
      limit: opts.limit ? String(opts.limit) : undefined,
    })
    try {
      return await this.request('GET', `/api/files/grep${query}`, undefined, REQUEST_TIMEOUT, {
        signal: controller.signal,
      })
    } finally {
      if (this.grepInFlight === controller) this.grepInFlight = null
    }
  }

  /**
   * Saves a file. base_mod_time is what the editor last read; the daemon
   * refuses the write when the file has changed since, which is the common case
   * of the agent editing the same file mid-session.
   *
   * The ETag rides along when there is one. It closes the gap a whole-second
   * mod time leaves open; a daemon that does not know the header ignores it.
   */
  writeFile(path: string, content: string, baseModTime?: string, etag?: string): Promise<WriteResult> {
    return this.request('PUT', '/api/file', { path, content, base_mod_time: baseModTime }, REQUEST_TIMEOUT, {
      headers: etag ? { 'If-Match': etag } : {},
    })
  }

  /** The files one session's tool calls wrote, newest first. Spec 65 B6. */
  async touchedFiles(sessionId: string): Promise<TouchedFile[]> {
    const res = await this.request<{ files?: TouchedFile[] }>(
      'GET',
      `/api/sessions/${encodeURIComponent(sessionId)}/touched`,
    )
    return res.files ?? []
  }

  // ─── Meta ──────────────────────────────────────────────────────────────

  async providers(): Promise<ProviderInfo[]> {
    const res = await this.request<{ providers?: ProviderInfo[] }>('GET', '/api/providers')
    return res.providers ?? []
  }

  async models(provider: string): Promise<ModelInfo[]> {
    const res = await this.request<{ models?: ModelInfo[] }>(
      'GET',
      `/api/providers/${encodeURIComponent(provider)}/models`,
    )
    return res.models ?? []
  }

  /**
   * Slash commands, flattened across providers.
   *
   * The daemon serves them keyed by provider id, because two agents can offer
   * the same command name meaning different things. Nothing here needs that
   * distinction yet, so they are flattened — but the wire shape is a map, and
   * declaring it as an array made every consumer iterate an object.
   */
  async commands(): Promise<CommandInfo[]> {
    const res = await this.request<{ commands?: Record<string, CommandInfo[]> }>(
      'GET',
      '/api/commands',
    )
    return Object.values(res.commands ?? {}).flat()
  }

  settings(): Promise<Record<string, unknown>> {
    return this.request('GET', '/api/settings')
  }

  updateSettings(settings: Record<string, unknown>): Promise<unknown> {
    return this.request('POST', '/api/settings', settings)
  }

  // ─── Remote desktop (spec 66) ──────────────────────────────────────────

  desktop(): Promise<DesktopState> {
    return this.request('GET', '/api/desktop')
  }

  /** Turns the host's remote desktop on or off; the daemon answers with its state. */
  enableDesktop(enabled: boolean): Promise<DesktopState> {
    return this.request('POST', '/api/desktop/enable', { enabled })
  }

  installDesktop(): Promise<{ started: boolean }> {
    return this.request('POST', '/api/desktop/install')
  }

  /**
   * A single-use pass for the tunnel. Not on the renderer's allow-list: the
   * main process asks for one on each dial and spends it at once.
   */
  desktopTicket(): Promise<{ ticket: string; expires_at: string }> {
    return this.request('POST', '/api/desktop/ticket')
  }

  /** Changes the session's text size live; the daemon answers with what it set. */
  setDesktopDisplay(dpi: number): Promise<{ dpi: number }> {
    return this.request('PUT', '/api/desktop/display', { dpi })
  }

  async devices(): Promise<DeviceInfo[]> {
    const res = await this.request<{ devices?: DeviceInfo[] }>('GET', '/api/auth/devices')
    return res.devices ?? []
  }

  /**
   * Unauthenticated — a host is reachable before pairing, and says which
   * version it runs. A daemon from before that field reported none, so an
   * absent version means "old enough not to say" rather than unknown.
   */
  async health(): Promise<{ ok: boolean; version?: string }> {
    try {
      const res = await this.fetch(`${this.baseUrl}/api/health`, { signal: AbortSignal.timeout(5_000) })
      if (!res.ok) return { ok: false }
      const body = (await res.json()) as { version?: string }
      return { ok: true, version: body.version }
    } catch {
      return { ok: false }
    }
  }
}

function queryString(params: Record<string, string | number | undefined>): string {
  const pairs = Object.entries(params).filter(([, v]) => v !== undefined && v !== '')
  if (pairs.length === 0) return ''
  return `?${pairs.map(([k, v]) => `${k}=${encodeURIComponent(String(v))}`).join('&')}`
}

/**
 * The error a refused request becomes.
 *
 * `code` is the daemon's machine-readable reason when it sent one. Older
 * routes put a short token in `error` instead, so that stands in.
 */
function failure(status: number, parsed: unknown, what: string): ApiError {
  const detail = (parsed ?? {}) as { error?: string; message?: string; code?: string; size?: number; limit?: number }
  // A file over the limit says by how much, which is the one useful thing to
  // tell somebody who cannot open it.
  if (status === 413 && typeof detail.size === 'number' && typeof detail.limit === 'number') {
    return new ApiError(status, `Too large (${megabytes(detail.size)}, the limit is ${megabytes(detail.limit)})`, 'too_large')
  }
  return new ApiError(
    status,
    detail.message ?? detail.error ?? `${what} failed with ${status}`,
    detail.code ?? detail.error,
  )
}

function megabytes(bytes: number): string {
  return `${Math.round(bytes / (1024 * 1024))} MB`
}

/** The JSON read, reshaped as a raw one, for a daemon that has no raw route. */
function rawFromJson(file: FileContent): RawFile {
  const bytes = file.encoding === 'base64' ? Buffer.from(file.content, 'base64') : Buffer.from(file.content, 'utf8')
  const body = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength) as ArrayBuffer
  return {
    status: 200,
    etag: file.etag,
    modTime: file.mod_time,
    size: file.size,
    contentType: '',
    encoding: file.encoding === 'base64' ? 'binary' : 'utf8',
    body,
  }
}

function safeParse(text: string): unknown {
  try {
    return JSON.parse(text)
  } catch {
    return { message: text }
  }
}
