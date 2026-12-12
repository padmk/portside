import { Loader2, Play } from 'lucide-react'
import type { DockerState } from '../../api/types'
import { useBusy } from '../servers/actions'
import { startEngine } from './actions'

/** Shown where containers would be while the engine is down: why, and a way to start it. */
export function EngineNotice({ docker, compact }: { docker: DockerState; compact?: boolean }) {
  const busy = useBusy('docker:start')
  if (docker.status === 'ready') return null
  const starting = docker.starting || busy
  const connecting = docker.status === 'connecting'
  const reason = docker.error && docker.error !== 'Docker is not running' ? docker.error : ''
  return (
    <div className={compact ? 'banner banner--warn' : 'ct-engine'} role="status">
      <div className="body">
        <strong>{connecting ? 'Connecting to Docker...' : starting ? 'Starting Docker...' : 'Docker is not running.'}</strong>{' '}
        {!connecting && !starting && <span>{`Containers show up here once the engine (${docker.engine}) answers.`}</span>}
        {reason && !starting && <span className="ct-engine-reason">{reason}</span>}
      </div>
      {!connecting && (
        <button type="button" className={compact ? 'btn' : 'btn btn--primary btn--lg'} disabled={starting} onClick={() => void startEngine()}>
          {starting ? <Loader2 size={16} className="spin" aria-hidden="true" /> : <Play size={15} fill="currentColor" aria-hidden="true" />}
          {starting ? 'Starting...' : 'Start Docker'}
        </button>
      )}
    </div>
  )
}
