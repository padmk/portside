import { useEffect, useId, useMemo, useRef } from 'react'
import { ChevronDown, ChevronRight, Play, RotateCw, Square, X } from 'lucide-react'
import type { BulkAction, GroupActions, ServerView, State } from '../../api/types'
import { STATUS_LABEL } from '../../ui/statusLabel'
import { useNow } from '../../ui/hooks'
import { groupAction, groupActionsOf, groupBusyKey, useActionBusy } from '../servers/actions'
import { ServerCard } from './ServerCard'
import { ServerRow } from './ServerRow'
import { buildSections, type Section } from './sections'
import {
  clearFilters,
  densityFor,
  layoutFor,
  toggleGroup,
  useOverviewState,
  type Density,
  type Layout,
} from './overviewState'
import './overview.css'

interface Props {
  servers: ServerView[]
  groups: string[]
  groupActions: State['groupActions']
}

export function Overview({ servers, groups, groupActions }: Props) {
  const { filter, status, filtering, collapsed, layoutChoice, cursor } = useOverviewState()
  const now = useNow(1000)
  const layout = layoutFor(layoutChoice, servers.length)
  const density = densityFor(servers.length)
  const overview = useRef<HTMLElement>(null)
  const sections = useMemo(() => buildSections(servers, groups, filter, status, collapsed), [servers, groups, filter, status, collapsed])
  const shown = sections.reduce((n, s) => n + s.shown.length, 0)

  useEffect(() => {
    overview.current?.scrollTo(0, 0)
  }, [filter, status])

  useEffect(() => {
    if (cursor) document.querySelector(`[data-card-name="${CSS.escape(cursor)}"]`)?.scrollIntoView({ block: 'nearest' })
  }, [cursor])

  return (
    <section ref={overview} className="overview" aria-label="Servers">
      <div className="overview-inner">
        {filtering && (
          <div className="filter-note" role="status">
            <span>
              {status && `${STATUS_LABEL[status]} · `}Showing {shown} of {servers.length}
              {sections.some((s) => s.titled && s.shown.length < s.all.length) && '. Group actions include hidden servers.'}
            </span>
            <button type="button" className="btn btn--sm" onClick={clearFilters}>
              <X size={14} aria-hidden="true" />
              Clear filter
            </button>
          </div>
        )}
        {sections.length === 0 && <p className="empty-note">{`No server matches "${filter || (status ? STATUS_LABEL[status] : '')}".`}</p>}
        {sections.map((s) => (
          <GroupSection
            key={s.group ?? '\0'}
            section={s}
            actions={groupActionsOf(groupActions, s.group)}
            layout={layout}
            density={density}
            now={now}
            cursor={cursor}
          />
        ))}
      </div>
    </section>
  )
}

interface SectionProps {
  section: Section
  actions: GroupActions
  layout: Layout
  density: Density
  now: number
  cursor: string | null
}

function GroupSection({ section, actions, layout, density, now, cursor }: SectionProps) {
  const { titled, collapsed } = section
  const key = section.group ?? ''
  const title = section.group ?? 'Other'
  // Tasks (oneshot) run to completion, so the count is of servers only.
  const servers = section.all.filter((s) => !s.oneshot)
  const running = servers.filter((s) => s.display === 'running').length
  const { busy, stopping } = useActionBusy(groupBusyKey(section.group))
  const act = (action: BulkAction) => groupAction(section.group, action)
  const bodyId = useId()
  const count = servers.length
    ? `${running} of ${servers.length} running`
    : `${section.all.length} ${section.all.length === 1 ? 'task' : 'tasks'}`

  return (
    <div className="group">
      {titled && (
        <div className="group-head">
          <button type="button" className="group-toggle" aria-expanded={!collapsed} aria-controls={collapsed ? undefined : bodyId} onClick={() => toggleGroup(key)}>
            {collapsed ? <ChevronRight size={18} aria-hidden="true" /> : <ChevronDown size={18} aria-hidden="true" />}
            <h2 className="group-name" title={title}>{title}</h2>
            <span className="group-count">{count}</span>
          </button>
          <div className="group-actions">
            <button type="button" className="btn btn--sm" aria-label={`Start ${title}`} disabled={busy || actions.start === 0} onClick={() => act('start')}>
              <Play size={13} fill="currentColor" aria-hidden="true" />
              Start all
            </button>
            <button type="button" className="btn btn--sm" aria-label={`Restart ${title}`} disabled={busy || actions.restart === 0} onClick={() => act('restart')}>
              <RotateCw size={13} aria-hidden="true" />
              Restart all
            </button>
            <button type="button" className="btn btn--sm" aria-label={`Stop ${title}`} disabled={stopping || actions.stop === 0} onClick={() => act('stop')}>
              <Square size={12} fill="currentColor" aria-hidden="true" />
              Stop all
            </button>
          </div>
        </div>
      )}
      {!collapsed &&
        (layout === 'cards' ? (
          <div className="cards" id={bodyId} data-density={density}>
            {section.shown.map((v) => (
              <ServerCard key={v.name} server={v} density={density} now={now} cursor={cursor === v.name} />
            ))}
          </div>
        ) : (
          <ul className="rows" id={bodyId}>
            {section.shown.map((v) => (
              <ServerRow key={v.name} server={v} now={now} cursor={cursor === v.name} />
            ))}
          </ul>
        ))}
    </div>
  )
}
