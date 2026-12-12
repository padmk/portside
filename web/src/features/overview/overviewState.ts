import { storageKey } from '../../brand'
import { write } from '../../state/prefs'
import { createStore, useStore } from '../../state/store'
import type { StatusGroupId } from './status'

export type Layout = 'cards' | 'list'

/** Above this many servers the overview starts in list mode. */
const CARDS_MAX = 12

const COLLAPSED_KEY = storageKey('collapsed')
const LAYOUT_KEY = storageKey('layout')

function loadCollapsed(): Set<string> {
  try {
    return new Set(JSON.parse(localStorage.getItem(COLLAPSED_KEY) ?? '[]') as string[])
  } catch {
    return new Set()
  }
}

function loadLayout(): Layout | null {
  try {
    const v = localStorage.getItem(LAYOUT_KEY)
    return v === 'cards' || v === 'list' ? v : null
  } catch {
    return null
  }
}

interface OverviewState {
  filter: string
  status: StatusGroupId | null
  collapsed: Set<string>
  filtering: boolean
  /** The user's explicit choice; null follows the server count. */
  layoutChoice: Layout | null
  /** The server the keyboard acts on in the overview. */
  cursor: string | null
}

let savedCollapsed = loadCollapsed()
const store = createStore<OverviewState>({
  filter: '', status: null, filtering: false, collapsed: savedCollapsed,
  layoutChoice: loadLayout(), cursor: null,
})

function publish(next: Partial<OverviewState>) {
  store.set({ ...store.get(), ...next })
}

// Each new search reveals all matches. Folding its results is temporary.
function changeFilter(filter: string, status: StatusGroupId | null) {
  if (filter === store.get().filter && status === store.get().status) return
  const filtering = filter.trim() !== '' || status !== null
  publish({ filter, status, filtering, cursor: null, collapsed: filtering ? new Set() : savedCollapsed })
}

export const setFilter = (filter: string) => changeFilter(filter, store.get().status)
export const setCursor = (cursor: string | null) => publish({ cursor })

/** Clicking the active status again clears it. */
export const toggleStatusFilter = (status: StatusGroupId) => changeFilter(store.get().filter, store.get().status === status ? null : status)
export const clearFilters = () => changeFilter('', null)

export function setLayout(layout: Layout) {
  write(LAYOUT_KEY, layout)
  publish({ layoutChoice: layout })
}

export function toggleGroup(key: string) {
  const next = new Set(store.get().collapsed)
  if (!next.delete(key)) next.add(key)
  if (!store.get().filtering) {
    savedCollapsed = next
    write(COLLAPSED_KEY, JSON.stringify([...next]))
  }
  publish({ collapsed: next })
}

export function useOverviewState(): OverviewState {
  return useStore(store)
}

export const layoutFor = (choice: Layout | null, count: number): Layout => choice ?? (count <= CARDS_MAX ? 'cards' : 'list')

/** How much room each card gets, from the number of servers. */
export type Density = 'solo' | 'roomy' | 'cozy' | 'compact'

export function densityFor(count: number): Density {
  if (count <= 1) return 'solo'
  if (count <= 4) return 'roomy'
  if (count <= CARDS_MAX) return 'cozy'
  return 'compact'
}
