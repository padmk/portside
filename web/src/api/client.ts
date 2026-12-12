import type {
  AgentResult,
  AgentsView,
  AppsView,
  BulkAction,
  BulkResult,
  BulkTarget,
  ContainerDetails,
  DiscoverResponse,
  KillRequest,
  ListenerView,
  OpenTarget,
  PairingCode,
  PeersResponse,
  RemoteConnection,
  RemoteOverview,
  ServerView,
  Settings,
  SettingsView,
  Spec,
  State,
} from './types'

export class ApiError extends Error {
  status: number
  code?: string
  /** The error reply's body as parsed, for the fields a code comes with. */
  detail?: unknown
  constructor(message: string, status: number, code?: string, detail?: unknown) {
    super(message)
    this.status = status
    this.code = code
    this.detail = detail
  }
}

/**
 * A response to a request made for a computer the dashboard no longer shows.
 * Callers drop it silently: its data and its errors belong to that computer.
 */
class StaleResponseError extends Error {
  constructor() {
    super('response from a computer no longer shown')
  }
}

export const isStale = (e: unknown) => e instanceof StaleResponseError

/** The message to show for a failed request, or null when it should not be shown. */
export const errorText = (e: unknown): string | null => (isStale(e) ? null : e instanceof Error ? e.message : String(e))

/**
 * Changes whenever the computer the dashboard shows changes. A request captures
 * it when dispatched; a response from an older generation is never published.
 */
let generation = 0
const stamps = new WeakMap<object, number>()

/** False for a response to a request made for a computer no longer shown. */
export const isCurrent = (data: object) => (stamps.get(data) ?? generation) === generation

const parse = (text: string): unknown => {
  try {
    return text ? JSON.parse(text) : null
  } catch {
    return null
  }
}

/**
 * How long a request waits for the daemon's whole answer. The longest a
 * dashboard request waits on purpose is a restart's stop and launch; a daemon
 * that accepted the request and stalled does not hold it longer.
 */
const REQUEST_TIMEOUT_MS = 180_000

/** Sends a request and returns the body text of a successful reply, with the generation it was made in. */
async function send(method: string, path: string, body: unknown, scoped: boolean): Promise<{ text: string; gen: number }> {
  if (scoped && !ready) throw new StaleResponseError()
  const gen = generation
  const stale = () => scoped && gen !== generation
  const signal = AbortSignal.timeout(REQUEST_TIMEOUT_MS)
  let res: Response
  let text: string
  try {
    res = await fetch(path, {
      method,
      headers: body === undefined ? undefined : { 'Content-Type': 'application/json' },
      body: body === undefined ? undefined : JSON.stringify(body),
      signal,
    })
    text = await res.text()
  } catch {
    if (stale()) throw new StaleResponseError()
    throw new ApiError(signal.aborted ? 'the daemon did not answer in time' : 'daemon unreachable', 0)
  }
  if (stale()) throw new StaleResponseError()
  if (!res.ok) {
    const e = (parse(text) ?? {}) as { error?: string; code?: string }
    throw new ApiError(e.error || res.statusText || `request failed (${res.status})`, res.status, e.code, e)
  }
  return { text, gen }
}

async function request<T>(method: string, path: string, body?: unknown, scoped = false): Promise<T> {
  const { text, gen } = await send(method, path, body, scoped)
  const data = parse(text)
  if (scoped && data !== null && typeof data === 'object') stamps.set(data, gen)
  return data as T
}

/** A GET to the computer shown that answers plain text. */
const text = async (path: string) => (await send('GET', path, undefined, true)).text

/**
 * Prefix of every daemon route that acts on the computer shown: '/api' for this
 * computer, `/api/peer/<dns name>` while connected to another one; the daemon
 * refuses a peer request naming a computer it is no longer connected to, so a
 * request never runs on a different computer than the one shown. Session and remote
 * routes always address the local daemon.
 */
const LOCAL = '/api'
const PEER_BASE = '/api/peer'
let base = LOCAL
let ready = false

/** Events and Disconnect work before the computer sends a compatible state.
 * Losing compatibility also invalidates replies still in flight. */
export function setMachine(peer: string | null, compatible: boolean) {
  const next = peer === null ? LOCAL : `${PEER_BASE}/${encodeURIComponent(peer)}`
  if (next === base && ready === compatible) return
  base = next
  ready = compatible
  generation++
}

/** A request to the computer shown; its response is dropped once another computer is shown. */
const on = <T>(method: string, path: string, body?: unknown) => request<T>(method, `${base}${path}`, body, true)

const enc = encodeURIComponent
/** The daemon encodes empty lists as null. */
const overview = (r: RemoteOverview): RemoteOverview => ({ ...r, share: { ...r.share, devices: r.share.devices ?? [] } })
const server = (name: string) => `/servers/${enc(name)}`
const container = (name: string) => `/containers/${enc(name)}`

export const api = {
  eventsPath: () => `${base}/events`,

  start: (name: string) => on<ServerView>('POST', `${server(name)}/start`, {}),
  stop: (name: string) => on<ServerView>('POST', `${server(name)}/stop`, {}),
  restart: (name: string) => on<ServerView>('POST', `${server(name)}/restart`, {}),
  bulk: (action: BulkAction, target: BulkTarget) =>
    on<{ results: BulkResult[] }>('POST', '/bulk', { action, ...target }),
  clearLogs: (name: string) => on<{ ok: boolean }>('DELETE', `${server(name)}/logs`),
  /** The retained output lines matching a case-insensitive pattern, each with `context` lines around it, as plain text. */
  logMatches: (name: string, match: string, context: number) =>
    text(`${base}${server(name)}/logs?${new URLSearchParams({ match, context: String(context), lines: '1000' })}`),
  iconUrl: (name: string) => `${base}${server(name)}/icon`,
  terminalPath: (name: string) => `${base}${server(name)}/terminal`,

  spec: (name: string) => on<Spec>('GET', `${server(name)}/spec`),
  createServer: (spec: Spec) => on<State>('POST', '/servers', spec),
  /** With the config revision the form was loaded from, 409 when the file changed since. */
  updateServer: (name: string, spec: Spec, revision?: string) => on<State>('PUT', server(name), { ...spec, revision }),
  deleteServer: (name: string) => on<State>('DELETE', server(name)),
  setEnabled: (name: string, enabled: boolean) => on<State>('POST', `${server(name)}/enabled`, { enabled }),

  config: () => on<{ path: string; text: string; revision: string }>('GET', '/config'),
  saveConfig: (text: string, revision: string) => on<State>('PUT', '/config', { text, revision }),
  settings: () => on<SettingsView>('GET', '/settings'),
  /** Writes the settings that differ from the file's; 409 when the file changed since `revision`. */
  saveSettings: (values: Settings, revision: string) => on<State>('PUT', '/settings', { ...values, revision }),
  /** retired: this dashboard address is no longer in use, and no sign-in reaches it again. */
  session: () => request<{ authenticated: boolean; retired?: boolean }>('GET', `${LOCAL}/session`),

  listeners: () => on<{ listeners: ListenerView[] }>('GET', '/listeners'),
  /** A 409 with code `port_busy` may name the current holder. */
  killListener: (req: KillRequest) => on<{ code?: string; error?: string }>('POST', '/listeners/kill', req),
  discover: (root?: string) =>
    on<DiscoverResponse>('GET', `/discover${root ? `?root=${enc(root)}` : ''}`).then((r) => ({
      ...r,
      suggestions: r.suggestions ?? [],
    })),
  freePort: () => on<{ port: number }>('GET', '/free-port'),

  container: (id: string) => on<ContainerDetails>('GET', container(id)),
  containerAction: (id: string, action: 'start' | 'stop' | 'restart') => on<{ ok: boolean }>('POST', `${container(id)}/${action}`, {}),
  recreate: (id: string, build: boolean, pull = false) => on<{ ok: boolean }>('POST', `${container(id)}/recreate`, { build, pull }),
  projectAction: async (id: string, action: 'start' | 'stop' | 'down', confirm = false) => {
    const result = await on<{ error?: string; output: string }>('POST', `${container(id)}/project/${action}`, { confirm })
    if (result.error) throw new Error(`${result.error}\n${result.output}`)
    return result
  },
  dismissJob: (name: string) => on<{ ok: boolean }>('DELETE', `${container(name)}/job`),
  startEngine: () => on<{ ok: boolean }>('POST', `/docker/start`, {}),
  containerLogsPath: (name: string) => `${base}${container(name)}/logs`,
  containerShellPath: (id: string) => `${base}${container(id)}/shell`,
  containerJobPath: (name: string) => `${base}${container(name)}/job/terminal?always=1`,

  /** Desktop actions; a remote daemon refuses them. */
  open: (target: OpenTarget, name?: string) => on<{ ok: boolean }>('POST', '/open', { target, name }),
  apps: () => request<AppsView>('GET', `${LOCAL}/apps`),
  setApp: (key: 'editor' | 'terminal', value: string) => request<AppsView>('PUT', `${LOCAL}/apps`, { key, value }),
  shutdown: () => on<{ ok: boolean }>('POST', '/shutdown', {}),
  /** Coding-agent setup of this computer; a remote daemon refuses it. */
  agents: () => request<AgentsView>('GET', `${LOCAL}/agents`),
  applyAgents: (ids: string[]) => request<AgentResult[]>('POST', `${LOCAL}/agents/apply`, { ids }),

  remote: () => request<RemoteOverview>('GET', `${LOCAL}/remote`).then(overview),
  peers: () => request<PeersResponse>('GET', `${LOCAL}/remote/peers`).then((r) => ({ ...r, peers: r.peers ?? [] })),
  /** Connects to a paired peer by DNS name; 401 with code `pairing_required` asks for a pairing code. */
  connect: (peer: string) => request<RemoteConnection>('POST', `${LOCAL}/remote/connect`, { peer }),
  /** Pairs with a peer using the code it issued, then connects; 403 `pairing_failed` for a wrong or expired code. */
  pair: (peer: string, code: string) => request<RemoteConnection>('POST', `${LOCAL}/remote/pair`, { peer, code }),
  disconnect: () => request<{ ok: boolean }>('POST', `${LOCAL}/remote/disconnect`, {}),
  /** Forwards the connected computer's port to another local port; 0 forwards it to the same number again. */
  forwardPort: (port: number, local: number) => request<RemoteConnection>('PUT', `${LOCAL}/remote/ports`, { port, local }),
  setForwarding: (port: number, on: boolean) => request<RemoteConnection>('PUT', `${LOCAL}/remote/forwarding`, { port, on }),
  share: (enabled: boolean) => request<RemoteOverview>('PUT', `${LOCAL}/remote/share`, { enabled }).then(overview),
  pairingCode: () => request<PairingCode>('POST', `${LOCAL}/remote/share/code`, {}),
  revokeDevice: (id: string) => request<RemoteOverview>('DELETE', `${LOCAL}/remote/share/devices/${enc(id)}`).then(overview),
}

export function wsUrl(path: string): string {
  const proto = location.protocol === 'https:' ? 'wss:' : 'ws:'
  return `${proto}//${location.host}${path}`
}
