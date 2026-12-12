import { Plug } from 'lucide-react'
import type { ServerView } from '../../api/types'
import { canFreePort, freeServerPort, useActionBusy } from './actions'
import { shortenHome } from './format'
import { useProtectedReason } from './holder'

/**
 * Explains that another process holds the server's port and offers to stop it and start the
 * server, or that the port forwards to the connected computer.
 */
export function PortBanner({ server: v }: { server: ServerView }) {
  const { busy } = useActionBusy(v.name)
  const ext = v.external
  const reason = useProtectedReason(ext?.pid, v.port)

  if (!ext) {
    if (!v.forwardedFrom) return null
    return (
      <div className="banner banner--info" role="status">
        <Plug size={18} aria-hidden="true" />
        <div className="body">
          <strong>{`Port ${v.port} is forwarded from ${v.forwardedFrom}`}</strong>
          <p className="banner-sub">Starting this server takes the port back.</p>
        </div>
      </div>
    )
  }
  const vars = { port: v.port, process: ext.command, pid: ext.pid, dir: ext.cwd ? shortenHome(ext.cwd) : '' }
  return (
    <div className="banner banner--info" role="status">
      <Plug size={18} aria-hidden="true" />
      <div className="body">
        <strong>{ext.cwd ? `Port ${vars.port} is used by ${vars.process} (pid ${vars.pid}) in ${vars.dir}` : `Port ${vars.port} is used by ${vars.process} (pid ${vars.pid})`}</strong>
        {reason && <p className="banner-sub">{`It cannot be stopped from here: ${reason}.`}</p>}
      </div>
      {reason === null && canFreePort(v) && (
        <button type="button" className="btn" disabled={busy} onClick={() => freeServerPort(v)}>
          Free port
        </button>
      )}
    </div>
  )
}
