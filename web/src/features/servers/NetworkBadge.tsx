import { useId, type CSSProperties } from 'react'
import { createPortal } from 'react-dom'
import { Wifi } from 'lucide-react'
import { openDialog } from '../../state/ui'
import { useLive } from '../../state/live'
import { containersOf } from '../containers/status'
import type { ServerView } from '../../api/types'
import { serverFix, type FixHint } from './exposure'
import './network.css'

interface Props {
  /** The port the notice is about; 0 for all of a server's listeners. */
  port: number
  fix: FixHint
  /** The server whose `lan = true` silences the notice; none for a container no server owns. */
  server?: string
}

/** Marks a listener that may be reachable from the network, with how to keep it on this computer. */
export function NetworkBadge({ port, fix, server }: Props) {
  const id = `net-${useId().replace(/[^a-zA-Z0-9]/g, '')}`
  const anchor = { '--net-anchor': `--${id}` } as CSSProperties
  // The popover lives in body: the badge sits in headings, which take no blocks.
  const hidePopover = () => document.getElementById(id)?.hidePopover()
  const pop = (
    <div id={id} popover="auto" className="net-pop" style={anchor} role="dialog" aria-label="May be reachable from the network">
      <p className="net-pop-title">{port > 0 ? `Port ${port} may be reachable from the network` : 'This server may be reachable from the network'}</p>
      <p>It listens on more than 127.0.0.1, so unless a firewall blocks it, other devices on the same network, such as public Wi-Fi, can connect to it.</p>
      <p>{fix.text}</p>
      {fix.code && <code className="net-code">{fix.code}</code>}
      {server && (
        <>
          <p>{`Meant to be reachable? Add this to [servers.${server}] to hide this notice:`}</p>
          <code className="net-code">lan = true</code>
        </>
      )}
      <p>To use it from your other Mac, connect the two computers instead.</p>
      <button type="button" className="btn btn--sm" onClick={() => { hidePopover(); openDialog({ kind: 'computers' }) }}>
        Computers
      </button>
    </div>
  )
  return (
    <>
      <button type="button" className="chip chip--warn net-badge" popoverTarget={id} style={anchor} title="May be reachable from the network: show how to keep it on this computer">
        <Wifi size={12} aria-hidden="true" />
        May be reachable from the network
      </button>
      {createPortal(pop, document.body)}
    </>
  )
}

/** The badge for a running server that may be reachable from the network and does not set `lan = true`. */
export function ServerNetworkBadge({ server: v }: { server: ServerView }) {
  const docker = useLive().state?.docker
  if (!v.networkWarning) return null
  const fix = serverFix(v.kind, v.port, v.kind === 'compose' ? containersOf(docker, v.name) : [])
  return <NetworkBadge port={0} fix={fix} server={v.temporary ? v.origin : v.name} />
}
