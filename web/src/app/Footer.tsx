import type { RemoteConnection, State } from '../api/types'
import type { Connection } from '../state/live'
import { Lamp } from '../ui/Lamp'
import { formatBytes, formatCpu } from '../features/servers/format'

export function Footer({ state, connection, remote }: { state: State; connection: Connection; remote: RemoteConnection | null }) {
  const host = remote?.peer.dnsName ?? '127.0.0.1'
  const alive = state.servers.filter((v) => v.hasProcess)
  const cpu = alive.reduce((n, s) => n + s.cpu, 0)
  const mem = alive.reduce((n, s) => n + s.mem, 0)
  return (
    <footer className="footer">
      <span className="mono">
        <Lamp status={connection === 'open' && (!remote || remote.status === 'open') ? 'running' : 'starting'} decorative />
        <span className="footer-host" title={host}>{host}</span>
        <span>:{state.daemon.port}</span>
      </span>
      <span className="spacer" />
      <span>CPU <span className="num">{formatCpu(cpu)}</span></span>
      <span>Memory <span className="num">{formatBytes(mem)}</span></span>
    </footer>
  )
}
