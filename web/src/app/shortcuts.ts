import { useEffect, useRef } from 'react'
import type { State } from '../api/types'
import { closeServer, onContainersPage, openContainers, selectServer } from '../state/route'
import { closeDialog, openAddServer, openDialog, showTerminal } from '../state/ui'
import { isPaletteKey, isSettingsKey, paletteKey, settingsMod } from '../ui/keys'
import { restartServer, startServer, toggleServer } from '../features/servers/actions'
import { buildSections, visibleServers } from '../features/overview/sections'
import {
  clearFilters,
  setCursor,
  setLayout,
  useOverviewState,
} from '../features/overview/overviewState'

/** The shortcut sheet and the key handler below describe the same set of keys. */
export interface ShortcutGroup {
  title: string
  items: { keys: string[]; label: string; chord?: boolean }[]
}

export const SHORTCUTS: ShortcutGroup[] = [
  {
    title: 'Move around',
    items: [
      { keys: ['j'], label: 'Next server' },
      { keys: ['k'], label: 'Previous server' },
      { keys: ['Enter'], label: 'Open details' },
      { keys: ['Esc'], label: 'Back to the overview' },
      { keys: ['/'], label: 'Filter servers' },
    ],
  },
  {
    title: 'Selected server',
    items: [
      { keys: ['s'], label: 'Start or stop' },
      { keys: ['r'], label: 'Restart' },
      { keys: ['o'], label: 'Open in the browser' },
      { keys: ['mod', 'F'], label: 'Search the output' },
    ],
  },
  {
    title: 'Anywhere',
    items: [
      { keys: ['mod', paletteKey], label: 'Command palette' },
      { keys: ['c'], label: 'Show cards' },
      { keys: ['l'], label: 'Show list' },
      { keys: ['g', 'p'], label: 'Ports', chord: true },
      { keys: ['g', 'd'], label: 'Containers', chord: true },
      { keys: ['g', 'c'], label: 'Edit config', chord: true },
      { keys: ['g', 's'], label: 'Settings', chord: true },
      { keys: [settingsMod, ','], label: 'Settings' },
      { keys: ['g', 'a'], label: 'Add server', chord: true },
      { keys: ['?'], label: 'This list' },
    ],
  },
]

const isTyping = (el: EventTarget | null) => {
  if (!(el instanceof HTMLElement)) return false
  return el.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName) || el.classList.contains('xterm-helper-textarea')
}

const FILTER_ID = 'overview-filter'

function focusFilter() {
  // In a detail page the filter lives on the overview, so go there first.
  closeServer()
  requestAnimationFrame(() => {
    const input = document.getElementById(FILTER_ID) as HTMLInputElement | null
    input?.focus()
    input?.select()
  })
}

export const filterInputId = FILTER_ID

/** Global keyboard handling: the palette, navigation, the selected server's actions and `g` chords. */
export function useShortcuts(state: State | null, selectedName: string | null) {
  const overview = useOverviewState()
  const latest = useRef({ state, selectedName, overview })
  latest.current = { state, selectedName, overview }

  useEffect(() => {
    let chord = 0
    const onKey = (e: KeyboardEvent) => {
      const { state, selectedName, overview } = latest.current
      const { filter, status, collapsed, cursor, filtering } = overview
      if (!state) return
      if (isPaletteKey(e)) {
        e.preventDefault()
        if (document.querySelector('dialog[open].palette')) closeDialog()
        else if (!document.querySelector('dialog[open]')) openDialog({ kind: 'palette' })
        return
      }
      if (isSettingsKey(e)) {
        e.preventDefault()
        openDialog({ kind: 'settings' })
        return
      }
      if (e.metaKey || e.ctrlKey || e.altKey || e.defaultPrevented) return
      const fromFilter = e.target instanceof HTMLInputElement && e.target.id === FILTER_ID &&
        !e.isComposing && (e.key === 'Enter' || e.key === 'ArrowDown')
      if ((!fromFilter && isTyping(e.target)) || document.querySelector('dialog[open]')) return
      if (e.target instanceof HTMLElement && e.target.closest('[role="menu"]')) return

      const { servers, groups } = state
      const inDetail = selectedName !== null && servers.some((s) => s.name === selectedName)
      // Shortcuts can only act on a server that is on screen now.
      const sections = inDetail ? buildSections(servers, groups) : buildSections(servers, groups, filter, status, collapsed)
      const order = onContainersPage() ? [] : visibleServers(sections)
      if (fromFilter) {
        e.preventDefault()
        const first = order[0]
        if (first) {
          e.target.blur()
          document.querySelector('[data-card-name]')?.scrollIntoView({ block: 'nearest' })
          setCursor(first.name)
          if (e.key === 'Enter') selectServer(first.name)
        }
        return
      }
      const current = order.find((s) => s.name === (inDetail ? selectedName : cursor))

      if (chord && Date.now() - chord < 1200) {
        chord = 0
        const dialogs: Record<string, () => void> = {
          p: () => openDialog({ kind: 'ports' }),
          d: openContainers,
          c: () => openDialog({ kind: 'config' }),
          s: () => openDialog({ kind: 'settings' }),
          a: () => openAddServer(),
        }
        const run = dialogs[e.key]
        if (run) {
          e.preventDefault()
          run()
          return
        }
      }
      chord = 0

      const step = (delta: number) => {
        if (order.length === 0) return
        const idx = current ? order.findIndex((s) => s.name === current.name) : -1
        const next = order[Math.max(0, Math.min(order.length - 1, idx < 0 ? (delta > 0 ? 0 : order.length - 1) : idx + delta))]
        if (!next) return
        if (inDetail) selectServer(next.name)
        else setCursor(next.name)
      }

      switch (e.key) {
        case 'g':
          chord = Date.now()
          break
        case '?':
          e.preventDefault()
          openDialog({ kind: 'shortcuts' })
          break
        case '/':
          e.preventDefault()
          focusFilter()
          break
        case 'c':
          setLayout('cards')
          break
        case 'l':
          setLayout('list')
          break
        case 'ArrowDown':
        case 'ArrowRight':
        case 'j':
          e.preventDefault()
          step(1)
          break
        case 'ArrowUp':
        case 'ArrowLeft':
        case 'k':
          e.preventDefault()
          step(-1)
          break
        case 'Enter':
          if (e.target instanceof HTMLElement && e.target.closest('button,a,summary')) break
          if (inDetail) showTerminal()
          else if (current) selectServer(current.name)
          else break
          e.preventDefault()
          break
        case 'Escape':
          if (onContainersPage()) closeServer()
          else if (inDetail) {
            setCursor(selectedName)
            closeServer()
          } else if (filtering) clearFilters()
          else setCursor(null)
          break
        case 's':
          if (current) toggleServer(current)
          break
        case 'r':
          // Restarts what the daemon takes a restart of, and brings back a crashed or exited server.
          if (current?.canRestart) restartServer(current.name)
          else if (current?.canStart && (current.status === 'crashed' || current.status === 'exited')) startServer(current.name)
          break
        case 'o':
          if (current?.url && current.isUp) window.open(current.url, '_blank', 'noreferrer')
          break
      }
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [])
}
