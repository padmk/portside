import { useEffect, useState } from 'react'
import { api, errorText } from '../../api/client'
import type { ContainerDetails, ContainerView } from '../../api/types'
import { selectServer } from '../../state/route'
import { Charts } from '../servers/Charts'
import { CopyButton } from '../../ui/CopyButton'
import { EnvTable } from '../servers/EnvTable'

/** What a container runs, how it is wired up, and its resource history. */
export function ContainerDetailsTab({ container: c }: { container: ContainerView }) {
  const [d, setD] = useState<ContainerDetails | null>(null)
  const [error, setError] = useState('')
  // Refetch when the container is replaced or changes state (health included).
  const sig = `${c.id}|${c.state}|${c.health ?? ''}`

  useEffect(() => {
    let live = true
    api
      .container(c.name)
      .then((r) => live && (setD(r), setError('')))
      .catch((e) => live && setError(errorText(e) ?? ''))
    return () => {
      live = false
    }
  }, [c.name, sig])

  return (
    <div className="details">
      <dl className="props">
        <dt>Image</dt>
        <dd><code>{c.image}</code></dd>

        {d?.command && (
          <>
            <dt>Command</dt>
            <dd className="cmd">
              <code>{d.command}</code>
              <CopyButton text={d.command} label="Copy" />
            </dd>
          </>
        )}

        {c.project && (
          <>
            <dt>Project / service</dt>
            <dd>
              <code>{c.project}{c.service ? ` / ${c.service}` : ''}</code>
              {c.server && (
                <button type="button" className="chip chip--link" onClick={() => selectServer(c.server!)}>
                  {c.server}
                </button>
              )}
            </dd>
          </>
        )}
        {d?.configFiles?.length ? (
          <>
            <dt>Compose files</dt>
            <dd className="ct-stack">
              {d.configFiles.map((f) => <code key={f}>{f}</code>)}
            </dd>
          </>
        ) : null}

        {d?.health && (
          <>
            <dt>Health check</dt>
            <dd className="ct-stack">
              <span>
                {d.health.status === 'healthy' || d.health.status === 'unhealthy' ? d.health.status : d.health.status === 'starting' ? 'checking' : 'none'}
                {d.health.failingStreak > 0 && <span className="muted"> · {d.health.failingStreak === 1 ? '1 failure in a row' : `${d.health.failingStreak} failures in a row`}</span>}
              </span>
              {d.health.output && <pre className="ct-output">{d.health.output}</pre>}
            </dd>
          </>
        )}
        {d?.error && (
          <>
            <dt>Error</dt>
            <dd><pre className="ct-output">{d.error}</pre></dd>
          </>
        )}

        {d?.restartPolicy && (
          <>
            <dt>Restart policy</dt>
            <dd><code>{d.restartPolicy}</code></dd>
          </>
        )}
        {(c.restarts ?? 0) > 0 && (
          <>
            <dt>Restarts</dt>
            <dd className="num">{c.restarts}</dd>
          </>
        )}

        <dt>Ports</dt>
        <dd>
          {c.ports?.length ? (
            c.ports.map((p) => (
              <span key={`${p.public}/${p.proto}`} className="chip chip--mono">
                {p.public} → {p.private}/{p.proto}
              </span>
            ))
          ) : (
            <span className="muted">None</span>
          )}
        </dd>

        {d && (
          <>
            <dt>Networks</dt>
            <dd className="ct-stack">
              {d.networks.length ? (
                d.networks.map((n) => (
                  <span key={n.name}>
                    <code>{n.name}</code>
                    {n.ip && <span className="muted mono"> {n.ip}</span>}
                    {n.aliases?.length ? <span className="muted"> · {n.aliases.join(', ')}</span> : null}
                  </span>
                ))
              ) : (
                <span className="muted">None</span>
              )}
            </dd>

            <dt>Volumes</dt>
            <dd className="ct-stack">
              {d.mounts.length ? (
                d.mounts.map((m) => (
                  <span key={m.destination} className="mono ct-mount">
                    <span>{m.type === 'volume' && m.name ? m.name : m.source}</span>
                    <span className="muted"> → </span>
                    <span>{m.destination}</span>
                    {m.readOnly && <span className="chip">read-only</span>}
                  </span>
                ))
              ) : (
                <span className="muted">None</span>
              )}
            </dd>

            <dt>Environment</dt>
            <dd>{d.env.length ? <EnvTable env={d.env} /> : <span className="muted">None</span>}</dd>
          </>
        )}
        {error && (
          <>
            <dt />
            <dd className="status-text--crashed">{error}</dd>
          </>
        )}
      </dl>
      {c.state === 'running' && <Charts server={c} />}
    </div>
  )
}
