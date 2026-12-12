import type { ReactNode } from 'react'

interface Props<T extends string> {
  tabs: readonly T[]
  current: T
  select: (tab: T) => void
  label: string
  /** Tab `id` is `${prefix}tab-${id}` and controls the panel `${prefix}panel-${id}`. */
  prefix: string
  className?: string
  children: (tab: T) => ReactNode
}

/**
 * A row of tabs. Left and Right select and focus the neighbouring tab, wrapping around; they are
 * handled here, so the global shortcuts do not also switch servers.
 */
export function Tabs<T extends string>({ tabs, current, select, label, prefix, className = 'tabs', children }: Props<T>) {
  const move = (from: T, by: number) => {
    const next = tabs[(tabs.indexOf(from) + by + tabs.length) % tabs.length]!
    select(next)
    requestAnimationFrame(() => document.getElementById(`${prefix}tab-${next}`)?.focus())
  }
  return (
    <div className={className} role="tablist" aria-label={label}>
      {tabs.map((id) => (
        <button
          key={id}
          type="button"
          role="tab"
          id={`${prefix}tab-${id}`}
          className="tab"
          aria-selected={current === id}
          aria-controls={`${prefix}panel-${id}`}
          tabIndex={current === id ? 0 : -1}
          onClick={() => select(id)}
          onKeyDown={(e) => {
            if (e.key !== 'ArrowRight' && e.key !== 'ArrowLeft') return
            e.preventDefault()
            e.stopPropagation()
            move(id, e.key === 'ArrowRight' ? 1 : -1)
          }}
        >
          {children(id)}
        </button>
      ))}
    </div>
  )
}
