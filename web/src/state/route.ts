import { useSyncExternalStore } from 'react'

/** The open server is carried in the URL hash as `#/<name>`; no hash means the overview. */
function serverFromHash(): string | null {
  const m = /^#\/([^/]+)(?:\/terminal)?$/.exec(location.hash)
  if (!m || !m[1]) return null
  try {
    return decodeURIComponent(m[1])
  } catch {
    return m[1]
  }
}

const serverHash = (name: string) => `#/${encodeURIComponent(name)}`

// A server name only identifies a selection on one computer. Keep that
// identity in each history entry, including a freshly opened deep link.
let machine: string | undefined

function read(): string | null {
  const owner = history.state?.machine
  if (owner !== undefined && owner !== machine) return null
  return serverFromHash()
}

function checkServerRoute(fromNavigation: boolean) {
  if (machine === undefined || !serverFromHash()) return
  // In the app, an untagged navigation comes from the menu bar. Its
  // local link can arrive before this window has heard about Disconnect.
  if (history.state?.machine === undefined) {
    const owner = fromNavigation && window.appBridge ? '' : machine
    history.replaceState({ machine: owner }, '')
  } else if (history.state.machine !== machine) closeServer()
}

export function setRouteMachine(next: string) {
  if (machine === next) return
  machine = next
  checkServerRoute(false)
}

window.addEventListener('popstate', () => checkServerRoute(true))

/** Whether the server's detail page is open. */
export const isSelected = (name: string) => read() === name

/** Opens a server's detail page, or the overview for `null`. Going from the overview to a server adds a history entry. */
export function selectServer(name: string | null) {
  const next = name ? serverHash(name) : ''
  if (location.hash === next && read() === name) return
  const url = next || location.pathname + location.search
  const entry = name ? { machine } : null
  if (name && !location.hash) history.pushState(entry, '', url)
  else history.replaceState(entry, '', url)
  window.dispatchEvent(new HashChangeEvent('hashchange'))
}

export const closeServer = () => selectServer(null)

/** `#/<name>/terminal` (used by the menu bar app's Show Logs) opens the server on its terminal. */
export function takeTerminalLink(): boolean {
  const m = /^#\/([^/]+)\/terminal$/.exec(location.hash)
  if (!m) return false
  history.replaceState(history.state, '', `#/${m[1]}`)
  return true
}

/**
 * `#settings` (the menu bar app's Settings item) opens Settings, and `#settings/agents` (its Connect
 * Coding Agents) opens it on the coding agents; null for any other hash.
 */
export function takeSettingsLink(): { section?: 'agents' } | null {
  const link = location.hash === '#settings' ? {} : location.hash === '#settings/agents' ? { section: 'agents' as const } : null
  if (link) history.replaceState(null, '', location.pathname + location.search)
  return link
}

export function useSelectedName(): string | null {
  return useSyncExternalStore(
    (cb) => (window.addEventListener('hashchange', cb), () => window.removeEventListener('hashchange', cb)),
    read,
  )
}

const CONTAINERS = '#containers'

/** Opens the containers page. */
export function openContainers() {
  if (location.hash === CONTAINERS) return
  history.pushState(null, '', CONTAINERS)
  window.dispatchEvent(new HashChangeEvent('hashchange'))
}

/** Whether the containers page is open. */
export const onContainersPage = () => location.hash === CONTAINERS

export function useContainersPage(): boolean {
  return useSyncExternalStore(
    (cb) => (window.addEventListener('hashchange', cb), () => window.removeEventListener('hashchange', cb)),
    onContainersPage,
  )
}
