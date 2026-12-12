import { api, isCurrent, setMachine, wsUrl } from '../api/client'
import { NAME_RE, type RemoteConnection, type ServerView, type State } from '../api/types'
import { setCursor } from '../features/overview/overviewState'
import { setRouteMachine } from './route'
import { createStore, useStore } from './store'
import { toast } from './toasts'

/**
 * retired: the tab's dashboard address is no longer in use (the daemon chose a new one when it
 * started afresh); no sign-in reaches it again, so the tab stops asking.
 */
export type Connection = 'connecting' | 'open' | 'reconnecting' | 'unauthorized' | 'retired'

interface Live {
  /** The state of the computer shown: this one, or the remote while connected. */
  state: State | null
  connection: Connection
  /** The daemon-wide connection to another computer; every tab follows it. */
  remote: RemoteConnection | null
  /**
   * The version of the computer's daemon when its API is older than MIN_API: the dashboard shows
   * that it needs updating instead of its state (null otherwise).
   */
  older: string | null
}

/**
 * The oldest daemon API (`api` in its health and state) the dashboard reads and drives. An older
 * daemon's state is never shown: its servers lack what the dashboard reads.
 */
const MIN_API = 4

/** The version of a daemon too old for the dashboard, or null when it is not. */
const olderThanNeeded = (s: Partial<State>): string | null =>
  (s.daemon?.api ?? 0) >= MIN_API ? null : typeof s.daemon?.version === 'string' ? s.daemon.version : '?'

/** The remote's port is forwarded to the same port here, so localhost:<port> opens it. */
export const isMirrored = (r: RemoteConnection, port: number) => r.mirrors.some((m) => m.port === port && !m.local && m.state === 'mirrored')

/** The local port the remote's port is forwarded to, or 0 when it is not forwarded. */
const forwardedTo = (r: RemoteConnection, port: number) => {
  const m = r.mirrors.find((x) => x.port === port && x.state === 'mirrored')
  return m ? (m.local ?? m.port) : 0
}

/**
 * Server URLs as this computer can open them. A forwarded remote port keeps
 * its direct URL, at the local port it is forwarded to; anything else goes
 * through the local daemon's proxy at <server>.<peer>.localhost.
 */
function localUrls(v: ServerView, r: RemoteConnection): ServerView {
  // The other computer's daemon supplies these addresses, so only plain
  // http(s) addresses and server names that are valid host labels become links.
  const webUrl = (raw: string) => {
    try {
      const u = new URL(raw)
      return u.protocol === 'http:' || u.protocol === 'https:' ? u : undefined
    } catch {
      return undefined
    }
  }
  const proxied = (raw: string) => {
    const u = webUrl(raw)
    if (!u || !NAME_RE.test(v.name)) return undefined
    return `http://${v.name}.${r.peer.label}.localhost:${r.localPort}${u.pathname}${u.search}`
  }
  let url: string | undefined
  const u = v.url ? webUrl(v.url) : undefined
  if (u) {
    const port = Number(u.port || (u.protocol === 'https:' ? 443 : 80))
    const local = forwardedTo(r, port)
    // Only the scheme, path and query come from the other computer; the
    // host is always this one.
    url = local ? `${u.protocol}//localhost:${local}${u.pathname}${u.search}` : proxied(u.toString())
  }
  return { ...v, url, alias: v.alias ? proxied(v.alias) : undefined }
}

const isObject = (v: unknown): v is Record<string, unknown> => typeof v === 'object' && v !== null && !Array.isArray(v)
const listOf = (v: unknown, item: (x: unknown) => boolean) => v == null || (Array.isArray(v) && v.every(item))
const isString = (v: unknown) => typeof v === 'string'
const isBoolean = (v: unknown) => typeof v === 'boolean'
const isNumber = (v: unknown) => typeof v === 'number'
const optional = (test: (v: unknown) => boolean) => (v: unknown) => v == null || test(v)
const strings = (v: unknown) => listOf(v, isString)

/** Whether every field named in spec passes its test. */
const fields = (v: unknown, spec: Record<string, (x: unknown) => boolean>) =>
  isObject(v) && Object.entries(spec).every(([k, test]) => test(v[k]))

/**
 * Whether a state from the other computer has the shape the dashboard reads:
 * the fields it uses directly, with their types.
 */
function fitsState(s: Record<string, unknown>): boolean {
  const docker = s.docker
  return (
    fields(s, { warnings: strings, groups: strings }) &&
    fields(s.daemon, { version: isString, port: isNumber }) &&
    // Older daemons leave out some config fields; those present must fit.
    fields(s.config, {
      path: optional(isString),
      pathDisplay: optional(isString),
      root: optional(isString),
      stateDir: optional(isString),
      revision: optional(isString),
      error: optional(isString),
      warnings: strings,
    }) &&
    listOf(s.servers, (v) =>
      fields(v, {
        name: isString,
        status: isString,
        url: optional(isString),
        alias: optional(isString),
        group: optional(isString),
        listenPorts: (ports) => listOf(ports, isNumber),
        note: optional(isString),
        port: optional(isNumber),
        display: isString,
        hasProcess: isBoolean,
        isUp: isBoolean,
        canStart: isBoolean,
        canStop: isBoolean,
        canRestart: isBoolean,
        heldWhileRetrying: isBoolean,
      }),
    ) &&
    (s.groupActions == null ||
      (isObject(s.groupActions) && Object.values(s.groupActions).every((a) => fields(a, { start: isNumber, stop: isNumber, restart: isNumber })))) &&
    (docker == null || (isObject(docker) && listOf(docker.containers, (c) => fields(c, { id: isString, name: isString }))))
  )
}

/** The daemon encodes empty lists and maps as null. */
function normalize(s: State, remote: RemoteConnection | null): State {
  const docker = s.docker ?? { status: 'connecting', engine: 'Docker', containers: [] }
  const servers = s.servers ?? []
  return {
    ...s,
    servers: remote ? servers.map((v) => localUrls(v, remote)) : servers,
    groups: s.groups ?? [],
    groupActions: s.groupActions ?? {},
    docker: { ...docker, containers: docker.containers ?? [] },
    remote,
  }
}

const normalizeRemote = (r: RemoteConnection): RemoteConnection => ({ ...r, mirrors: r.mirrors ?? [] })

const store = createStore<Live>({ state: null, connection: 'connecting', remote: null, older: null })

function publish(next: Partial<Live>) {
  const previous = store.get()
  const live = { ...previous, ...next }
  // Resolve the selection before mounting the next computer's terminal.
  const peer = live.remote?.peer.dnsName
  if (peer !== previous.remote?.peer.dnsName) setCursor(null)
  if (live.state || peer) setRouteMachine(peer ?? '')
  setMachine(peer ?? null, live.state !== null)
  store.set(live)
}

/** The last state as the daemon sent it, before URLs are rewritten for the remote. */
let raw: State | null = null
/** The version of the shown computer's daemon while it is too old (Live.older). */
let older: string | null = null

let socket: WebSocket | null = null
let retry = 0
let timer: number | undefined
let started = false
/**
 * Whether the local stream's daemon takes {"usage": bool}. The daemon counts
 * a stream as showing usage until told otherwise, and samples less often
 * while none does, so a hidden tab says it shows nothing.
 */
let usageSent = false

function sendUsage() {
  if (!usageSent || store.get().remote || socket?.readyState !== WebSocket.OPEN) return
  socket.send(JSON.stringify({ usage: !document.hidden }))
}

const backoff = () => Math.min(10_000, 500 * 2 ** retry++)

function enterRemote(next: RemoteConnection) {
  const remote = normalizeRemote(next)
  // Another computer's state never stands in for this one's, or for a different remote's.
  if (store.get().remote?.peer.dnsName !== remote.peer.dnsName) {
    raw = null
    older = null
  }
  publish({ remote, state: raw ? normalize(raw, remote) : null, older })
}

function leaveRemote() {
  const was = store.get().remote
  if (!was) return
  raw = null
  older = null
  publish({ remote: null, state: null, older })
  toast(`Disconnected from ${was.peer.name}`)
}

function replace(ws: WebSocket | null) {
  window.clearTimeout(timer)
  const old = socket
  socket = ws
  old?.close()
}

async function openLocal() {
  replace(null)
  // Without a session the socket would be refused; say so instead of retrying blindly.
  try {
    const s = await api.session()
    if (s.retired) {
      publish({ connection: 'retired' })
      return
    }
    if (!s.authenticated) {
      publish({ connection: 'unauthorized' })
      timer = window.setTimeout(() => void openLocal(), 3000)
      return
    }
  } catch {
    /* daemon unreachable: the socket below fails and schedules a retry */
  }
  if (socket) return
  const ws = new WebSocket(wsUrl('/api/events'))
  socket = ws
  usageSent = false
  ws.onopen = () => {
    // During a hand-off from the remote stream the peer stream's own retries count.
    if (store.get().remote) return
    retry = 0
    publish({ connection: 'open' })
  }
  ws.onmessage = (ev) => {
    if (socket !== ws || typeof ev.data !== 'string') return
    let msg: State
    try {
      msg = JSON.parse(ev.data) as State
    } catch {
      return
    }
    if (msg.remote) {
      enterRemote(msg.remote)
      openPeer()
      return
    }
    leaveRemote()
    // A hand-off from the remote stream ends here; this stream's own retries start over.
    retry = 0
    if (!usageSent && msg.daemon?.idleSampleIntervalMs) {
      usageSent = true
      if (document.hidden) sendUsage()
    }
    older = olderThanNeeded(msg)
    raw = older === null ? msg : null
    publish({ state: raw ? normalize(raw, null) : null, older, connection: 'open' })
  }
  ws.onclose = () => {
    if (socket !== ws) return
    socket = null
    publish({ connection: 'reconnecting' })
    timer = window.setTimeout(() => void openLocal(), backoff())
  }
  ws.onerror = () => ws.close()
}

/** The remote's live state through the local daemon. */
function openPeer() {
  const ws = new WebSocket(wsUrl(api.eventsPath()))
  replace(ws)
  ws.onmessage = (ev) => {
    if (socket !== ws || typeof ev.data !== 'string') return
    let msg: Partial<State> & { remote?: RemoteConnection | null }
    try {
      msg = JSON.parse(ev.data) as typeof msg
    } catch {
      return
    }
    retry = 0
    if (!msg.remote) {
      // The connection ended; the local stream takes over and reports it.
      void openLocal()
      return
    }
    if (store.get().remote?.peer.dnsName !== msg.remote.peer.dnsName) enterRemote(msg.remote)
    const remote = normalizeRemote(msg.remote)
    // Until the remote answers, a frame carries only the connection. The
    // other computer's daemon supplies the state, so one of another shape is
    // dropped and the last one that fit stays; one too old is not shown.
    if (msg.daemon && msg.servers !== undefined) {
      const tooOld = olderThanNeeded(msg)
      if (tooOld !== null) {
        raw = null
        older = tooOld
      } else if (fitsState(msg)) {
        raw = msg as State
        older = null
      }
    }
    publish({ remote, state: raw ? normalize(raw, remote) : null, older, connection: 'open' })
  }
  ws.onclose = () => {
    if (socket !== ws) return
    socket = null
    // The daemon closes this socket when the connection ends; the local stream says whether it did.
    // The first reconnect is immediate; later ones back off.
    let delay = 0
    if (retry === 0) retry = 1
    else delay = backoff()
    timer = window.setTimeout(() => void openLocal(), delay)
  }
  ws.onerror = () => ws.close()
}

export function startLive() {
  if (started) return
  started = true
  void openLocal()
  document.addEventListener('visibilitychange', sendUsage)
  window.addEventListener('online', () => {
    if (!socket && store.get().connection !== 'retired') {
      retry = 0
      void openLocal()
    }
  })
}

/** Switches this tab to a connection made here, without waiting for the daemon's broadcast. */
export function followRemote(remote: RemoteConnection) {
  if (store.get().remote?.peer.dnsName === remote.peer.dnsName) return
  retry = 0
  enterRemote(remote)
  openPeer()
}

/** Returns to this computer's stream after a disconnect made here. */
export function followLocal() {
  retry = 0
  void openLocal()
}

/**
 * Mutations that answer with a full State feed it straight into the store,
 * unless the dashboard has switched computers since the request was made.
 */
export function applyState(state: State) {
  if (!isCurrent(state) || olderThanNeeded(state) !== null) return
  raw = state
  publish({ state: normalize(state, store.get().remote) })
}

/** The state shown, for code outside React render. */
export const currentState = () => store.get().state

export function useLive(): Live {
  return useStore(store)
}

/** The connected remote, or null on this computer. */
export const useRemote = () => useLive().remote
