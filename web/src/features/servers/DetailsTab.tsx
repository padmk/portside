import { useEffect, useState } from 'react'
import { useLive } from '../../state/live'
import { FolderOpen } from 'lucide-react'
import { api } from '../../api/client'
import type { ServerView, Spec } from '../../api/types'
import { selectServer } from '../../state/route'
import { openOnDesktop } from './actions'
import { CopyButton } from '../../ui/CopyButton'
import { Charts } from './Charts'
import { EnvTable } from './EnvTable'
import { RESTART_LABEL } from './format'

export function DetailsTab({ server: v, servers }: { server: ServerView; servers: ServerView[] }) {
  const [spec, setSpec] = useState<Spec | null>(null)
  const { state, remote } = useLive()
  // Any edit to the file (env, health, dependencies) changes the revision.
  const sig = `${v.name}|${state?.config.revision ?? ''}`

  useEffect(() => {
    let live = true
    api.spec(v.name).then((s) => live && setSpec(s)).catch(() => live && setSpec(null))
    return () => {
      live = false
    }
  }, [sig])

  const env = Object.entries(spec?.env ?? {}).map(([key, value]) => ({ key, value }))
  const known = new Set(servers.map((s) => s.name))

  return (
    <div className="details">
      <Charts server={v} />

      <dl className="props">
        <dt>Command</dt>
        <dd className="cmd">
          <code><span aria-hidden="true">$ </span>{v.cmd}</code>
          <CopyButton text={v.cmd} label="Copy" />
        </dd>

        <dt>Directory</dt>
        <dd className="dir">
          <code>{v.dirDisplay}</code>
          {!remote && (
            <button type="button" className="icon-btn icon-btn--sm" aria-label="Open folder" title="Open folder" onClick={() => openOnDesktop('folder', v.name)}>
              <FolderOpen size={16} />
            </button>
          )}
        </dd>

        <dt>Port</dt>
        <dd>
          {v.port > 0 ? <><code>{v.port}</code>{v.portAuto && <span className="chip">auto</span>}</> : <span className="muted">no port</span>}
          {v.listenPorts?.length ? <span className="chip chip--warn">{`listening on ${v.listenPorts.join(', ')}`}</span> : null}
        </dd>

        <dt>PID</dt>
        <dd>{v.pid ? <code>{v.pid}</code> : <span className="muted">–</span>}</dd>

        {!!v.pid && v.tool && (
          <>
            <dt>Runs under</dt>
            <dd><code>{v.tool}</code></dd>
          </>
        )}

        <dt>Depends on</dt>
        <dd className="deps">
          {v.dependsOn?.length ? (
            v.dependsOn.map((d) =>
              known.has(d) ? (
                <button key={d} type="button" className="chip chip--link" onClick={() => selectServer(d)}>
                  {d}
                </button>
              ) : (
                <span key={d} className="chip">{d}</span>
              ),
            )
          ) : (
            <span className="muted">None</span>
          )}
        </dd>

        <dt>Restart policy</dt>
        <dd>{RESTART_LABEL[v.restart === 'on-failure' || v.restart === 'always' ? v.restart : 'no']}</dd>

        {spec?.health && (
          <>
            <dt>Health check</dt>
            <dd><code>{spec.health}</code></dd>
          </>
        )}
        {spec?.stopTimeout && (
          <>
            <dt>Stop timeout</dt>
            <dd><code>{spec.stopTimeout}</code></dd>
          </>
        )}

        <dt>Environment</dt>
        <dd>
          {env.length ? (
            <EnvTable env={env} />
          ) : (
            <span className="muted">None</span>
          )}
        </dd>
      </dl>
    </div>
  )
}
