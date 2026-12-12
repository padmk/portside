import { ExternalLink, Play, RotateCw, Square, SquareTerminal, Unplug } from 'lucide-react'
import type { ReactNode } from 'react'
import type { ServerView } from '../../api/types'
import { t } from '../../i18n'
import { selectServer } from '../../state/route'
import { showTerminal } from '../../state/ui'
import { canStopAndStart, restartServer, startServer, stopAndStart, stopServer, useActionBusy } from './actions'
import { useProtectedReason } from './holder'

interface Props {
  server: ServerView
  /** Hides "View logs" where the terminal is already on screen. */
  inDetail?: boolean
}

/** The Stop icon button; a temporary server's Stop also removes it. */
export function StopButton({ server: v, disabled, large }: { server: ServerView; disabled: boolean; large?: boolean }) {
  return (
    <button type="button" className={`icon-btn icon-btn--boxed${large ? ' icon-btn--lg' : ''}`} aria-label={t(v.temporary ? 'action.stopRemoveName' : 'action.stopName', { name: v.name })} title={t(v.temporary ? 'action.stopRemove' : 'action.stop')} disabled={disabled} onClick={() => stopServer(v.name)}>
      <Square size={large ? 15 : 14} fill="currentColor" />
    </button>
  )
}

export function viewLogs(name: string) {
  selectServer(name)
  showTerminal()
}

/**
 * One clear primary action per state, with the rest as icon buttons:
 * stopped starts, running opens, crashed restarts, a held port is taken over.
 * A server waiting for its automatic restart can also be stopped.
 */
export function StateActions({ server: v, inDetail }: Props) {
  const { busy, stopping } = useActionBusy(v.name)
  // A crashed server whose port another process holds while it waits for its automatic restart offers
  // what an external holder gets (Stop it and start, and Stop for the pending restart), not Restart.
  const status = v.heldWhileRetrying ? 'external' : v.display
  const reason = useProtectedReason(v.external?.pid, v.port)

  const logs = !inDetail && (
    <button type="button" className="btn btn--lg" onClick={() => viewLogs(v.name)}>
      <SquareTerminal size={17} aria-hidden="true" />
      {t('card.viewLogs')}
    </button>
  )
  const restart = (
    <button type="button" className="icon-btn icon-btn--boxed icon-btn--lg" aria-label={t('action.restartName', { name: v.name })} title={t('action.restart')} disabled={busy} onClick={() => restartServer(v.name)}>
      <RotateCw size={18} />
    </button>
  )
  const stop = <StopButton server={v} disabled={stopping} large />
  const primary = (onClick: () => void, icon: ReactNode, label: string, disabled = busy) => (
    <button type="button" className="btn btn--primary btn--lg" disabled={disabled} onClick={onClick}>
      {icon}
      {label}
    </button>
  )
  const progress = (label: string) => (
    <div className="progress" role="status">
      <span className="progress-label">{label}</span>
      <span className="progress-bar" aria-hidden="true" />
    </div>
  )

  if (v.restartPending && status !== 'external') {
    return (
      <div className="actions">
        {primary(() => void startServer(v.name), <RotateCw size={17} aria-hidden="true" />, t('action.restart'))}
        {logs}
        <span className="actions-spacer" />
        {stop}
      </div>
    )
  }

  switch (status) {
    case 'running':
    case 'unready':
      return (
        <div className="actions">
          {v.url ? (
            <a className="btn btn--primary btn--lg" href={v.url} target="_blank" rel="noreferrer">
              {t('common.open')}
              <ExternalLink size={17} aria-hidden="true" />
            </a>
          ) : (
            (logs || <span className="actions-note">{t('detail.noPort')}</span>)
          )}
          <span className="actions-spacer" />
          {restart}
          {stop}
        </div>
      )
    case 'starting':
      return (
        <div className="actions">
          {progress(t(v.oneshot && v.pid ? 'card.taskRunning' : 'card.starting'))}
          {stop}
        </div>
      )
    case 'stopping':
      // A Stop cancels the start that follows a restart's stop.
      return (
        <div className="actions">
          {progress(t('card.stopping'))}
          {v.canStop && stop}
        </div>
      )
    case 'crashed':
      return (
        <div className="actions">
          {primary(() => void startServer(v.name), <RotateCw size={17} aria-hidden="true" />, t('action.restart'))}
          {logs}
        </div>
      )
    case 'blocked':
    case 'external': {
      let main: ReactNode
      if (!v.external) main = primary(() => void startServer(v.name), <Play size={16} fill="currentColor" aria-hidden="true" />, t('action.start'))
      else if (reason) main = <span className="actions-note">{t('card.protected')}</span>
      else main = primary(() => stopAndStart(v), <Unplug size={17} aria-hidden="true" />, t('free.stopAndStart'), busy || reason !== null || !canStopAndStart(v))
      return (
        <div className="actions">
          {main}
          {logs}
          {v.restartPending && (
            <>
              <span className="actions-spacer" />
              {stop}
            </>
          )}
        </div>
      )
    }
    default:
      return <div className="actions">{primary(() => void startServer(v.name), <Play size={16} fill="currentColor" aria-hidden="true" />, t('action.start'))}</div>
  }
}
