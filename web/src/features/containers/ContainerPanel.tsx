import { lazy, Suspense, useState } from 'react'
import { ExternalLink, Hammer, MoreHorizontal, Play, RefreshCcw, RotateCw, Square, X } from 'lucide-react'
import { api } from '../../api/client'
import type { ContainerView } from '../../api/types'
import { isMirrored, useRemote } from '../../state/live'
import { setContainerTab, useUi, type ContainerTab } from '../../state/ui'
import { Lamp } from '../../ui/Lamp'
import { Menu, MenuItem } from '../../ui/Menu'
import { useNow } from '../../ui/hooks'
import { useBusy } from '../servers/actions'
import { CopyButton } from '../../ui/CopyButton'
import { Tabs } from '../../ui/Tabs'
import { formatAgo, formatUptime } from '../servers/format'
import { composeFix } from '../servers/exposure'
import { NetworkBadge } from '../servers/NetworkBadge'
import { busyKey, containerAction, dismissJob, recreate } from './actions'
import { ContainerDetailsTab } from './ContainerDetailsTab'
import { containerStatus, failed, JOB_LABEL } from './status'

const TAB_LABEL: Record<ContainerTab, string> = { logs: 'Logs', shell: 'Shell', details: 'Details', job: 'Job' }

const TerminalPane = lazy(() => import('../terminal/TerminalPane').then((m) => ({ default: m.TerminalPane })))

/** One container: what it is doing, its actions, and its logs, shell and details. */
export function ContainerPanel({ container: c }: { container: ContainerView }) {
  const now = useNow(1000)
  const { containerTab } = useUi()
  const busy = useBusy(busyKey(c.name))
  const st = containerStatus(c)
  const running = c.state === 'running'
  const jobRunning = !!c.job?.running
  const tabs: ContainerTab[] = ['logs', 'shell', 'details', ...(c.job ? (['job'] as const) : [])]
  const tab = tabs.includes(containerTab) ? containerTab : 'logs'
  const web = (c.ports ?? []).filter((p) => p.proto === 'tcp')
  const remote = useRemote()
  // On another computer, localhost:<port> opens this computer's service unless the port is forwarded.
  const opensHere = (port: number) => !remote || isMirrored(remote, port)
  const portHint = (p: { public: number; private: number }) =>
    opensHere(p.public)
      ? `localhost:${p.public} to port ${p.private} in the container`
      : `Port ${p.public} on ${remote?.peer.name ?? ''}, to port ${p.private} in the container. Not forwarded to this computer.`

  let when = ''
  if (running && c.startedAt) when = `up ${formatUptime(c.startedAt, now)}`
  else if (c.finishedAt) when = `${formatAgo(c.finishedAt, now)} ago`

  const rebuild = (build: boolean, pull = false) => {
    void recreate(c.name, build, pull).then((r) => r && setContainerTab('job'))
  }

  return (
    <section className="ct-panel" aria-label={`Container ${c.name}`}>
      <header className="ct-head">
        <div className="ct-title">
          <h3>
            {c.name}
            <CopyButton text={c.name} label="Copy container name" />
          </h3>
          <p className={`ct-state status-text--${st.lamp}`}>
            <Lamp status={st.lamp} label={st.label} decorative large />
            <span className="state-label">{st.label}</span>
            {failed(c) && c.exitCode !== undefined && <span className="chip chip--bad">{`code ${c.exitCode}`}</span>}
            {c.oomKilled && <span className="chip chip--bad">out of memory</span>}
            {when && <span className="ct-when num">{when}</span>}
          </p>
          <p className="ct-image mono" title={c.image}>{c.image}</p>
        </div>
        {web.length > 0 && (
          <ul className="ct-ports" aria-label="Ports">
            {web.map((p) => (
              <li key={`${p.public}/${p.proto}`}>
                {running && opensHere(p.public) ? (
                  <a className="chip chip--mono chip--link" href={`http://localhost:${p.public}`} target="_blank" rel="noreferrer" title={portHint(p)}>
                    {p.public}
                    <ExternalLink size={12} aria-hidden="true" />
                  </a>
                ) : (
                  <span className="chip chip--mono" title={portHint(p)}>{p.public}</span>
                )}
                {p.networkWarning && <NetworkBadge port={p.public} fix={composeFix(p.public, p.private)} server={c.server} />}
              </li>
            ))}
          </ul>
        )}
        <span className="spacer" />
        <div className="ct-actions">
          {running || c.state === 'restarting' ? (
            <>
              <button type="button" className="icon-btn icon-btn--boxed" aria-label={`Restart ${c.name}`} title="Restart" disabled={busy || jobRunning} onClick={() => containerAction(c.name, 'restart')}>
                <RotateCw size={16} />
              </button>
              <button type="button" className="icon-btn icon-btn--boxed" aria-label={`Stop ${c.name}`} title="Stop" disabled={busy || jobRunning} onClick={() => containerAction(c.name, 'stop')}>
                <Square size={14} fill="currentColor" />
              </button>
            </>
          ) : (
            <button type="button" className="btn btn--primary" disabled={busy || jobRunning || c.state === 'removing'} onClick={() => containerAction(c.name, 'start')}>
              <Play size={14} fill="currentColor" aria-hidden="true" />
              Start
            </button>
          )}
          {c.project && c.service && c.workingDir && !c.oneOff && (
            <Menu label="More actions" trigger={<MoreHorizontal size={18} />} className="icon-btn icon-btn--boxed">
              <MenuItem icon={<RefreshCcw size={16} />} disabled={busy || jobRunning} onSelect={() => rebuild(false)}>Recreate</MenuItem>
              {c.buildable ? (
                <MenuItem icon={<Hammer size={16} />} disabled={busy || jobRunning} onSelect={() => rebuild(true)}>Rebuild and recreate</MenuItem>
              ) : (
                <MenuItem icon={<RefreshCcw size={16} />} disabled={busy || jobRunning} onSelect={() => rebuild(false, true)}>Pull and recreate</MenuItem>
              )}
            </Menu>
          )}
        </div>
      </header>

      <Tabs tabs={tabs} current={tab} select={setContainerTab} label={`Container ${c.name}`} prefix="c" className="tabs ct-tabs">
        {(id) => (
          <>
            {id === 'job' && c.job ? JOB_LABEL[c.job.kind].name : TAB_LABEL[id]}
            {id === 'job' && jobRunning && <span className="ct-busy" aria-hidden="true" />}
          </>
        )}
      </Tabs>
      <div className="tabpanel" role="tabpanel" id={`cpanel-${tab}`} aria-labelledby={`ctab-${tab}`}>
        <Suspense fallback={null}>
          {tab === 'logs' && (
            <TerminalPane
              key={`logs:${c.name}`}
              source={api.containerLogsPath(c.name)}
              resume
              interactive={false}
              input="none"
              emptyText="No logs."
              waitingText="Waiting for output..."
            />
          )}
          {tab === 'shell' && (running ? <Shell name={c.name} /> : <p className="ct-none">Start the container to open a shell.</p>)}
          {tab === 'details' && <ContainerDetailsTab container={c} />}
          {tab === 'job' && c.job && (
            <>
              <div className={`banner ${c.job.error ? 'banner--bad' : 'banner--info'} ct-job`} role="status">
                <div className="body">
                  {c.job.running ? JOB_LABEL[c.job.kind].running : c.job.error ? `Failed: ${c.job.error}` : 'Done.'}
                </div>
                {!c.job.running && (
                  <button type="button" className="icon-btn" aria-label="Dismiss" title="Dismiss" onClick={() => dismissJob(c.name)}>
                    <X size={16} />
                  </button>
                )}
              </div>
              <TerminalPane
                key={`job:${c.name}:${c.job.startedAt}`}
                source={api.containerJobPath(c.name)}
                interactive={false}
                input="none"
                emptyText="Waiting for output..."
                waitingText="Waiting for output..."
              />
            </>
          )}
        </Suspense>
      </div>
    </section>
  )
}

/** A shell session; when it ends, a new one starts on request. */
function Shell({ name }: { name: string }) {
  const [session, setSession] = useState(0)
  return (
    <TerminalPane
      key={`shell:${name}:${session}`}
      source={api.containerShellPath(name)}
      interactive
      input="always"
      reconnect={false}
      emptyText=""
      waitingText="Opening a shell..."
      ended={
        <button type="button" className="btn btn--primary" onClick={() => setSession((n) => n + 1)}>
          New session
        </button>
      }
    />
  )
}
