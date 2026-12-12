import type { ServerView } from '../../api/types'
import { STATUS_LABEL } from '../../ui/statusLabel'
import { selectServer } from '../../state/route'
import { Lamp } from '../../ui/Lamp'
import { buildSections } from '../overview/overviewState'

interface Props {
  servers: ServerView[]
  groups: string[]
  selected: string
}

/** Every server, grouped, for switching without going back to the overview. */
export function DetailRail({ servers, groups, selected }: Props) {
  const sections = buildSections(servers, groups, '', null)
  const titled = servers.some((s) => s.group)
  return (
    <nav className="rail" aria-label="Switch server">
      {sections.map((s) => (
        <div key={s.group ?? '\0'} className="rail-group">
          {titled && <h2 className="rail-title">{s.group ?? 'Other'}</h2>}
          <ul>
            {s.shown.map((v) => {
              const status = v.display
              return (
                <li key={v.name}>
                  <button type="button" className="list-item rail-item" aria-current={v.name === selected ? 'page' : undefined} onClick={() => selectServer(v.name)}>
                    <Lamp status={status} />
                    <span className="rail-name">{v.name}</span>
                    <span className="sr-only">{STATUS_LABEL[status]}</span>
                    {v.port > 0 && <span className="rail-port mono">{v.port}</span>}
                  </button>
                </li>
              )
            })}
          </ul>
        </div>
      ))}
    </nav>
  )
}
