import { storageKey } from '../brand'
import {
  DEFAULT_FAMILY,
  DEFAULT_MODE,
  isFamilyId,
  isModeChoice,
  themeFor,
  type ModeChoice,
  type ThemeId,
  type ThemeMode,
} from '../theme/registry'
import { createStore, useStore } from './store'

const FAMILY_KEY = storageKey('themeFamily')
const MODE_KEY = storageKey('themeMode')
/** Earlier versions stored only 'light' or 'dark' under this key. */
const LEGACY_MODE_KEY = storageKey('theme')

function read(key: string): string | null {
  try {
    return localStorage.getItem(key)
  } catch {
    return null
  }
}

export function write(key: string, value: string | null) {
  try {
    if (value === null) localStorage.removeItem(key)
    else localStorage.setItem(key, value)
  } catch {
    /* storage unavailable */
  }
}

const systemDark = window.matchMedia('(prefers-color-scheme: dark)')

function initialFamily(): string {
  const v = read(FAMILY_KEY)
  return isFamilyId(v) ? v : DEFAULT_FAMILY
}

function initialMode(): ModeChoice {
  const v = read(MODE_KEY) ?? read(LEGACY_MODE_KEY)
  return isModeChoice(v) ? v : DEFAULT_MODE
}

interface Prefs {
  family: string
  modeChoice: ModeChoice
  /** The mode in effect: the explicit choice, or the system setting. */
  mode: ThemeMode
  themeId: ThemeId
}

const resolveMode = (c: ModeChoice): ThemeMode => (c === 'system' ? (systemDark.matches ? 'dark' : 'light') : c)

function build(family: string, modeChoice: ModeChoice): Prefs {
  const mode = resolveMode(modeChoice)
  return { family, modeChoice, mode, themeId: themeFor(family, mode) }
}

const store = createStore(build(initialFamily(), initialMode()))

/** Puts the theme and mode on the root element. */
function apply(prefs: Prefs) {
  const root = document.documentElement
  root.dataset.theme = prefs.themeId
  root.dataset.mode = prefs.mode
  root.style.colorScheme = prefs.mode
}

function publish(next: Prefs) {
  apply(next)
  store.set(next)
}

apply(store.get())
systemDark.addEventListener('change', () => {
  const { family, modeChoice } = store.get()
  publish(build(family, modeChoice))
})

export function setThemeFamily(family: string) {
  if (!isFamilyId(family)) return
  write(FAMILY_KEY, family)
  publish(build(family, store.get().modeChoice))
}

export function setThemeMode(mode: ModeChoice) {
  write(MODE_KEY, mode)
  publish(build(store.get().family, mode))
}

/** Flips between light and dark within the current family. */
export const toggleThemeMode = () => setThemeMode(store.get().mode === 'dark' ? 'light' : 'dark')

export function usePrefs(): Prefs {
  return useStore(store)
}
