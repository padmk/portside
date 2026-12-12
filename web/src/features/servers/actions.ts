import { api, ApiError, isCurrent } from '../../api/client'
import type { BulkAction, BulkTarget, GroupActions, Listener, OpenTarget, ServerView, State } from '../../api/types'
import { applyState, currentState } from '../../state/live'
import { isSelected, selectServer } from '../../state/route'
import { createStore, useStore } from '../../state/store'
import { toast, toastError } from '../../state/toasts'
import { openDialog, resetTerminal } from '../../state/ui'
import { t } from '../../i18n'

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

/** Whether the daemon names the process holding v's port well enough for Stop it and start. */
export const canStopAndStart = (v: ServerView) => !!v.external?.pid && !!v.external.start

/** Asks before stopping the process holding v's port and then starting v. */
export function stopAndStart(v: ServerView) {
  if (v.external && canStopAndStart(v)) openDialog({ kind: 'stopAndStart', name: v.name, holder: v.external })
}

/**
 * Has the daemon free the port holder holds (SIGTERM, or SIGKILL with force), then start
 * thenStart. Resolves to the process still holding the port when it outlasted the signal, null
 * once the port is free; other failures reject.
 */
export async function freePort(holder: Listener, force: boolean, thenStart?: string): Promise<Listener | null> {
  const run = () => api.killListener({ port: holder.port, pid: holder.pid, start: holder.start ?? '', force, thenStart })
  try {
    await (thenStart ? runOn(thenStart, run) : run())
    return null
  } catch (e) {
    const busy = e instanceof ApiError && e.code === 'busy' ? (e.detail as { holder?: Listener } | undefined)?.holder : undefined
    if (busy?.start) return busy
    throw e
  }
}

/** Runs fn as a request on key, which shows key busy meanwhile; failures reject. */
async function runOn<T>(key: string, fn: () => Promise<T>): Promise<T> {
  busy.set(new Set(busy.get()).add(key))
  try {
    return await fn()
  } finally {
    const next = new Set(busy.get())
    next.delete(key)
    busy.set(next)
  }
}

export function toggleServer(v: ServerView) {
  if (v.canStop) return stopServer(v.name)
  if (v.status !== 'stopping') return startServer(v.name)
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

/**
 * Saves the config through `save`, shows the state it answers with, and
 * offers to restart the running servers the save left on their old settings.
 */
/** Saves through save, applies the new state and offers to restart servers the edit made stale. */
export async function saveConfig(save: () => Promise<State>): Promise<State> {
  // Taken before the request: the event stream may deliver the new state before the reply.
  const was = new Set(currentState()?.servers.filter((v) => v.stale).map((v) => v.name))
  const after = await save()
  applyState(after)
  const names = after.servers.filter((v) => v.stale && v.hasProcess && !was.has(v.name)).map((v) => v.name)
  if (names.length === 0 || !isCurrent(after)) return after
  toast(t('stale.toast', { n: names.length }), 'info', {
    label: t('action.restart'),
    run: () => void bulk('stale', 'restart', { servers: names }),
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
    toast(t('menu.daemonStopped'))
  })
