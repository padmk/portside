import { lazy, Suspense, useEffect } from 'react'
import { AlertTriangle, ArrowLeft } from 'lucide-react'
import { api } from '../../api/client'
import type { DockerState, ServerView } from '../../api/types'
import { STATUS_LABEL } from '../../ui/statusLabel'
import { closeServer } from '../../state/route'
import { pickContainer, setTab, showTerminalSearch, useUi, type DetailTab } from '../../state/ui'
import { Lamp } from '../../ui/Lamp'
import { useNow } from '../../ui/hooks'
import { isModKey } from '../../ui/keys'
import { Tabs } from '../../ui/Tabs'
import { restartServer, useActionBusy } from './actions'
import { Address } from './Address'
import { DetailsTab } from './DetailsTab'
import { formatUptime } from './format'
import { isDegraded, serverNote } from './note'
import { PortBanner } from './PortBanner'
import { ProjectTile } from './ProjectTile'
import { ScheduleBadge } from './ScheduleBadge'
import { TaskBadge } from './TaskBadge'
import { TemporaryBadge } from './TemporaryBadge'
import { WatchBadge } from './WatchBadge'
import { ServerNetworkBadge } from './NetworkBadge'
import { ServerMenu } from './ServerMenu'
import { StateActions } from './StateActions'
import { ContainersView } from '../containers/ContainersView'
import { EngineNotice } from '../containers/EngineNotice'
import { containerIssues, containersOf, containerStatus, shortName, usesDocker } from '../containers/status'
import './detail.css'

const TAB_LABEL: Record<DetailTab, string> = { terminal: 'Terminal', containers: 'Containers', details: 'Details' }

const TerminalPane = lazy(() => import('../terminal/TerminalPane').then((m) => ({ default: m.TerminalPane })))

interface Props {
  server: ServerView
  servers: ServerView[]
  docker: DockerState
}

export function DetailPane({ server: v, servers, docker }: Props) {
  const ui = useUi()
  const { busy } = useActionBusy(v.name)
  const now = useNow(1000)
  const status = v.display
  const alive = v.hasProcess
  const note = serverNote(v)
  const containers = containersOf(docker, v.name)
  const issues = containerIssues(v, containers)
  const dockerDown = docker.status === 'unavailable' && usesDocker(v)
  const tabs: DetailTab[] = containers.length > 0 || usesDocker(v) ? ['terminal', 'containers', 'details'] : ['terminal', 'details']
  const tab = tabs.includes(ui.tab) ? ui.tab : 'terminal'

  // Find on this page searches the server's output, wherever the focus is.
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (!isModKey(e, 'f')) return
      if (e.defaultPrevented || document.querySelector('dialog[open]')) return
      e.preventDefault()
      showTerminalSearch()
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [])

  return (
    <section className="detail" aria-label={`Server ${v.name}`}>
      <header className="detail-head">
        <button type="button" className="icon-btn icon-btn--boxed icon-btn--lg" aria-label="All servers" title="Back to the overview (Esc)" onClick={closeServer}>
          <ArrowLeft size={19} />
        </button>
        <ProjectTile server={v} size={48} />
        <div className="detail-title">
          <h2>
            {v.group && <span className="grp">{v.group}<span aria-hidden="true"> / </span></span>}
            {v.name} <TaskBadge server={v} /> <ScheduleBadge server={v} /> <WatchBadge server={v} /> <TemporaryBadge server={v} /> <ServerNetworkBadge server={v} />
          </h2>
          <p className={`detail-status status-text--${status}`}>
            <Lamp status={status} decorative large />
            <span className="state-label">{STATUS_LABEL[status]}</span>
            {note && <span className={isDegraded(v, note) ? 'note-text note-text--warn' : 'note-text'} title={note}>{note}</span>}
          </p>
        </div>
        <Address server={v} />
        <dl className="vitals">
          <div>
            <dt>PID</dt>
            <dd className="num mono">{v.pid ?? '–'}</dd>
          </div>
          <div>
            <dt>Uptime</dt>
            <dd className="num">{alive && v.startedAt ? formatUptime(v.startedAt, now) : '–'}</dd>
          </div>
          <div>
            <dt>Restarts</dt>
            <dd className="num">{v.restarts ?? 0}</dd>
          </div>
        </dl>
        <span className="spacer" />
        <StateActions server={v} inDetail />
        <ServerMenu server={v} className="icon-btn icon-btn--boxed icon-btn--lg" />
      </header>

      {(v.external || v.forwardedFrom) && <PortBanner server={v} />}
      {v.stale && alive && (
        <div className="banner banner--warn" role="status">
          <AlertTriangle size={18} aria-hidden="true" />
          <div className="body">
            <strong>Config changed.</strong> This process runs with the previous settings. Restart to apply the new ones.
          </div>
          <button type="button" className="btn" disabled={busy || !v.canRestart} onClick={() => restartServer(v.name)}>
            Restart
          </button>
        </div>
      )}

      {dockerDown && tab !== 'containers' && <EngineNotice docker={docker} compact />}
      {issues.length > 0 && tab !== 'containers' && (
        <div className="banner banner--bad" role="status">
          <AlertTriangle size={18} aria-hidden="true" />
          <div className="body">
            {issues.length === 1
              ? `Container ${shortName(issues[0]!)}: ${containerStatus(issues[0]!).label}`
              : `Containers need attention: ${issues.map(shortName).join(', ')}`}
          </div>
          <button
            type="button"
            className="btn"
            onClick={() => {
              pickContainer(v.name, issues[0]!.name)
              setTab('containers')
            }}
          >
            Show
          </button>
        </div>
      )}

      <Tabs tabs={tabs} current={tab} select={setTab} label={`Server ${v.name}`} prefix="">
        {(id) => (
          <>
            {TAB_LABEL[id]}
            {id === 'containers' && containers.length > 0 && <span className={`tab-count${issues.length ? ' tab-count--issue' : ''}`}>{containers.length}</span>}
          </>
        )}
      </Tabs>
      {/* The terminal stays mounted behind the other tabs: no reconnect, and scroll and search are kept. */}
      <div className="tabpanel" role="tabpanel" id="panel-terminal" aria-labelledby="tab-terminal" hidden={tab !== 'terminal'}>
        <Suspense fallback={null}>
          <TerminalPane
            key={`${v.name}:${ui.terminalEpoch}`}
            source={api.terminalPath(v.name)}
            interactive={v.isUp}
            filterLines={(pattern) => api.logMatches(v.name, pattern, 2)}
            searchSignal={ui.focusSearch}
            // A start under way (waiting for its dependencies) needs no hint to start it.
            emptyText={v.status === 'starting' ? 'No output yet. It appears here once the process starts.' : 'No output yet. Start the server to see it here.'}
            waitingText="Waiting for output..."
          />
        </Suspense>
      </div>
      {tab !== 'terminal' && (
        <div className="tabpanel" role="tabpanel" id={`panel-${tab}`} aria-labelledby={`tab-${tab}`}>
          {tab === 'containers' ? <ContainersView docker={docker} containers={containers} scope={v.name} /> : <DetailsTab server={v} servers={servers} />}
        </div>
      )}
    </section>
  )
}
