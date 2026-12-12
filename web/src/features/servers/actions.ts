import { api, ApiError, isCurrent } from '../../api/client'
import type { BulkAction, BulkTarget, GroupActions, Listener, OpenTarget, ServerView, State } from '../../api/types'
import { applyState, currentState } from '../../state/live'
import { isSelected, selectServer } from '../../state/route'
import { createStore, useStore } from '../../state/store'
import { toast, toastError } from '../../state/toasts'
import { openDialog, resetTerminal } from '../../state/ui'

/** The keys whose request is in flight. */
const busy = createStore<ReadonlySet<string>>(new Set())

export const useBusy = (key: string): boolean => useStore(busy).has(key)

/**
 * The key a Stop on key (a server's name or a bulk key) is in flight under. It is apart from the
 * other requests on key: a Stop the daemon offers (canStop) cancels a start or restart still in
 * flight, so their request must not hold it up.
 */
const stopKey = (key: string) => `stop:${key}`

/** Whether a request on key is in flight (busy, a Stop among them) and whether a Stop is (stopping). */
export function useActionBusy(key: string): { busy: boolean; stopping: boolean } {
  const keys = useStore(busy)
  const stopping = keys.has(stopKey(key))
  return { busy: stopping || keys.has(key), stopping }
}

/** Runs one request per key at a time and reports failures as toasts. */
export async function run<T>(key: string, fn: () => Promise<T>): Promise<T | undefined> {
  if (busy.get().has(key)) return undefined
  busy.set(new Set(busy.get()).add(key))
  try {
    return await fn()
  } catch (e) {
    toastError(e)
    if (e instanceof ApiError && e.code === 'port_busy') selectServer(key)
    return undefined
  } finally {
    const next = new Set(busy.get())
    next.delete(key)
    busy.set(next)
  }
}

export const startServer = (name: string) => run(name, () => api.start(name))
export const stopServer = (name: string) => run(stopKey(name), () => api.stop(name))
export const restartServer = (name: string) => run(name, () => api.restart(name))

/** Both the initial confirmation and Force kill need an identified holder of the same port. */
const knownHolder = (h: Listener | undefined, port: number): h is Listener =>
  h != null && h.port === port && Number.isInteger(h.pid) && h.pid > 0 && typeof h.start === 'string' && h.start.length > 0

export const canFreePort = (v: ServerView) => knownHolder(v.external, v.port)

/** Asks before stopping the process holding v's port; v itself starts only with its own Start. */
export function freeServerPort(v: ServerView) {
  if (v.external && canFreePort(v)) openDialog({ kind: 'freePort', name: v.name, holder: v.external })
}

/**
 * Has the daemon free the port holder holds (SIGTERM, or SIGKILL with force); it starts nothing.
 * Resolves to the process holding the port after the attempt, null once the port
 * is free; other failures reject.
 */
export async function freePort(holder: Listener, force: boolean): Promise<Listener | null> {
  try {
    const reply = await api.killListener({ port: holder.port, pid: holder.pid, start: holder.start ?? '', force })
    if (reply?.code !== 'free' || reply.error) throw new Error(reply?.error || 'The daemon did not confirm the port is free')
    return null
  } catch (e) {
    const busy = e instanceof ApiError && e.status === 409 && e.code === 'port_busy' ? (e.detail as { holder?: Listener } | undefined)?.holder : undefined
    if (knownHolder(busy, holder.port)) return busy
    throw e
  }
}

export function toggleServer(v: ServerView) {
  if (v.canStop) return stopServer(v.name)
  if (v.canStart) return startServer(v.name)
}

export async function bulk(key: string, action: BulkAction, target: BulkTarget) {
  const busyKey = `bulk:${key}`
  const res = await run(action === 'stop' ? stopKey(busyKey) : busyKey, () => api.bulk(action, target))
  const failed = res?.results.filter((r) => r.error) ?? []
  for (const f of failed) toast(`${f.name}: ${f.error}`, 'error')
}

/** The busy key of a group's actions (null for the servers without a group), for useActionBusy. */
export const groupBusyKey = (group: string | null) => `bulk:${group ?? '\0'}`

/**
 * Runs a group's action (null: the servers without a group); the daemon picks the members it
 * applies to and orders them by dependencies.
 */
export const groupAction = (group: string | null, action: BulkAction) => bulk(group ?? '\0', action, { groups: [group ?? ''] })

const noGroupActions: GroupActions = { start: 0, stop: 0, restart: 0 }

/**
 * How many members of a group (null: the servers without one) each group action applies to, from
 * the state's groupActions as the daemon sent them.
 */
export const groupActionsOf = (all: State['groupActions'], group: string | null): GroupActions => all[group ?? ''] ?? noGroupActions

/** Stops every server, after a confirmation when more than one would stop. */
export function stopAll(servers: ServerView[]) {
  if (servers.filter((v) => v.canStop).length > 1) openDialog({ kind: 'stopAll' })
  else void bulk('all', 'stop', { all: true })
}

/** Saves through save, applies the new state and offers to restart servers the edit made stale. */
export async function saveConfig(save: () => Promise<State>): Promise<State> {
  // Taken before the request: the event stream may deliver the new state before the reply.
  const was = new Set(currentState()?.servers.filter((v) => v.stale).map((v) => v.name))
  const after = await save()
  applyState(after)
  const names = new Set(after.servers.filter((v) => v.stale && v.canRestart && !was.has(v.name)).map((v) => v.name))
  if (names.size === 0 || !isCurrent(after)) return after
  toast(names.size === 1 ? '1 server uses the old config' : `${names.size} servers use the old config`, 'info', {
    label: 'Restart',
    run: () => {
      // The toast can outlive a stop, a restart or a switch to another computer.
      if (!isCurrent(after)) return
      const targets = currentState()?.servers.filter((v) => names.has(v.name) && v.stale && v.canRestart)
      if (!targets?.length) return toast('No servers are available to restart')
      void bulk('stale', 'restart', { servers: targets.map((v) => v.name) })
    },
  })
  return after
}

/** Deletes the output the daemon keeps for a server; terminals showing it start over. */
export const clearScrollback = (name: string) =>
  run(`clear:${name}`, async () => {
    await api.clearLogs(name)
    resetTerminal()
  })

export const setEnabled = (name: string, enabled: boolean) =>
  run(name, async () => applyState(await api.setEnabled(name, enabled)))

/** Stops a temporary server, which removes it. */
export const removeTemporary = (name: string) =>
  run(stopKey(name), async () => {
    await api.stop(name)
    if (isSelected(name)) selectServer(null)
  })

export const removeServer = (name: string) =>
  run(name, async () => {
    applyState(await api.deleteServer(name))
    if (isSelected(name)) selectServer(null)
  })

export const openOnDesktop = (target: OpenTarget, name?: string) =>
  run(`open:${target}:${name ?? ''}`, async () => {
    await api.open(target, name)
  })

export const stopDaemon = () =>
  run('daemon', async () => {
    await api.shutdown()
    toast('Daemon is stopping')
  })
