import { AlertTriangle, ArrowLeftRight, Info, Plug } from 'lucide-react'
import type { ServerView } from '../../api/types'
import { STATUS_LABEL } from '../../ui/statusLabel'
import { useLive } from '../../state/live'
import { selectServer } from '../../state/route'
import { Lamp } from '../../ui/Lamp'
import { Sparkline } from '../../ui/charts'
import { Address } from '../servers/Address'
import { Charts } from '../servers/Charts'
import { formatAgo, formatBytes, formatCpu, formatUptime } from '../servers/format'
import { isDegraded, serverNote } from '../servers/note'
import { ProjectTile } from '../servers/ProjectTile'
import { ServerBadges } from '../servers/ServerBadges'
import { ServerMenu } from '../servers/ServerMenu'
import { StateActions } from '../servers/StateActions'
import { ContainerStrip } from '../containers/ContainerStrip'
import { containerIssues, containersOf, containerStatus, shortName } from '../containers/status'
import { LogPreview } from './LogPreview'
import type { Density } from './overviewState'

const LOG_LINES: Record<Density, number> = { solo: 6, roomy: 5, cozy: 4, compact: 3 }

interface Props {
  server: ServerView
  density: Density
  now: number
  cursor: boolean
}

export function ServerCard({ server: v, density, now, cursor }: Props) {
  const status = v.display
  const alive = v.hasProcess
  const cpu = v.cpuHistory ?? []
  const mem = v.memHistory ?? []

  const note = serverNote(v)
  const degraded = isDegraded(v, note)
  const held = v.external
    ? `Port ${v.port} is used by ${v.external.command} (pid ${v.external.pid})`
    : v.forwardedFrom
      ? `Port ${v.port} is forwarded from ${v.forwardedFrom}`
      : ''
  const ago = !alive ? formatAgo(v.exitedAt, now) : ''
  const containers = containersOf(useLive().state?.docker, v.name)
  const issue = containerIssues(v, containers)[0]

  return (
    <div className="card-cell">
      <article className="card" data-status={status} data-density={density} data-alive={alive || undefined} data-cursor={cursor || undefined} data-card-name={v.name}>
        <div className="card-main">
          <header className="card-head">
            <ProjectTile server={v} size={density === 'solo' ? 56 : 48} />
            <div className="card-title">
              <h3>
                <button type="button" className="card-open" title={v.name} onClick={() => selectServer(v.name)} aria-label={`Show details for ${v.name}`}>
                  {v.name}
                </button>
              </h3>
              <p className={`card-state status-text--${status}`}>
                <Lamp status={status} decorative large />
                <span className="state-label">{STATUS_LABEL[status]}</span>
                {alive && v.startedAt && <span className="state-time num">{formatUptime(v.startedAt, now)}</span>}
                {!alive && ago && <span className="state-time">{`${ago} ago`}</span>}
              </p>
            </div>
            <div className="card-flags">
              <ServerBadges server={v} now={now} />
            </div>
            <ServerMenu server={v} className="icon-btn icon-btn--lg" />
          </header>

          <div className="card-addr">
            <Address server={v} />
          </div>
          <ContainerStrip server={v} containers={containers} />

          {density === 'solo' && alive && (
            <dl className="card-vitals">
              <div>
                <dt>Uptime</dt>
                <dd className="num">{v.startedAt ? formatUptime(v.startedAt, now) : '–'}</dd>
              </div>
              <div>
                <dt>PID</dt>
                <dd className="num mono">{v.pid ?? '–'}</dd>
              </div>
              <div>
                <dt>Restarts</dt>
                <dd className="num">{v.restarts ?? 0}</dd>
              </div>
            </dl>
          )}
          <div className="card-stats">
            {alive ? (
              <>
                <span className="stat">
                  <span className="stat-label">CPU</span>
                  <Sparkline values={cpu} className="stat-spark stat-spark--cpu" width={88} height={26} />
                  <span className="num stat-value">{formatCpu(v.cpu)}</span>
                </span>
                <span className="stat">
                  <span className="stat-label">Memory</span>
                  <Sparkline values={mem} className="stat-spark stat-spark--mem" width={88} height={26} />
                  <span className="num stat-value">{formatBytes(v.mem)}</span>
                </span>
                {v.pid ? (
                  <span className="stat stat--pid">
                    <span className="stat-label">PID</span>
                    <span className="num stat-value mono">{v.pid}</span>
                  </span>
                ) : null}
              </>
            ) : (
              <span className="stat-idle">Not running</span>
            )}
          </div>

          <p className="card-cmd mono" title={v.cmd}>
            <span aria-hidden="true">$ </span>
            {v.cmd}
          </p>
        </div>

        <div className="card-side">
          <LogPreview lines={v.tail ?? []} count={LOG_LINES[density]} dim={!alive} />
          {density === 'solo' && alive && (
            <div className="card-charts">
              <Charts server={v} />
            </div>
          )}
        </div>

        <div className="card-foot">
          {note && (
            <p className={`note note--${degraded ? 'starting' : status}`}>
              {status === 'crashed' || status === 'blocked' || degraded ? (
                <AlertTriangle size={16} aria-hidden="true" />
              ) : v.forwardedFrom && !alive ? (
                <ArrowLeftRight size={16} aria-hidden="true" />
              ) : (
                <Info size={16} aria-hidden="true" />
              )}
              <span>{note}</span>
            </p>
          )}
          {issue && !note && (
            <p className="note note--crashed">
              <AlertTriangle size={16} aria-hidden="true" />
              <span>{`Container ${shortName(issue)}: ${containerStatus(issue).label}`}</span>
            </p>
          )}
          {held && !note && !issue && (
            <p className="note note--external">
              <Plug size={16} aria-hidden="true" />
              <span>{held}</span>
            </p>
          )}
          <StateActions server={v} />
        </div>
      </article>
    </div>
  )
}
