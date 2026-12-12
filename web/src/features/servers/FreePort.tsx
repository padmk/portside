import { useState } from 'react'
import type { Listener } from '../../api/types'
import { toast, toastError } from '../../state/toasts'
import { ConfirmDialog } from '../dialogs/ConfirmDialog'
import { freePort } from './actions'

interface Props {
  /** The process on the port, as the daemon reported it. */
  holder: Listener
  /** The server the process blocks; the dialog says once the port is free and starts nothing. */
  server?: string
  onClose: () => void
  /** Called once the port is free. */
  onFreed?: () => void
}

/**
 * Asks before the daemon stops the process holding a port, then frees it: SIGTERM first, and
 * after a "port still busy" reply the same dialog offers Force kill (SIGKILL) for the process
 * that holds it then. A blocked server is left to its own Start.
 */
export function FreePortConfirm({ holder, server, onClose, onFreed }: Props) {
  const [target, setTarget] = useState({ holder, force: false })
  const h = target.holder
  const vars = { port: h.port, process: h.command, pid: h.pid, name: server ?? '' }
  const [title, message, label] = target.force
    ? [`Port ${vars.port} is still busy`, `${vars.process} (pid ${vars.pid}) holds the port now. Force kill sends SIGKILL. Unsaved work in that process is lost.`, 'Force kill']
    : server
      ? [`Free port ${vars.port} for ${vars.name}?`, `${vars.process} (pid ${vars.pid}) is sent SIGTERM. Unsaved work in that process is lost. This does not start ${vars.name} or cancel automatic restarts.`, 'Free port']
      : [`Kill the process on port ${vars.port}?`, `${vars.process} (pid ${vars.pid}) is sent SIGTERM. Unsaved work in that process is lost.`, 'Kill']
  return (
    <ConfirmDialog
      title={title}
      message={message}
      confirmLabel={label}
      onClose={onClose}
      onConfirm={async () => {
        let busy
        try {
          busy = await freePort(h, target.force)
        } catch (e) {
          // A final answer (another process on the port now, or
          // refused): shown, and the dialog closes rather than
          // offering the same request again.
          toastError(e)
          return
        }
        if (busy) {
          setTarget({ holder: busy, force: true })
          return false
        }
        if (server) toast(`Port ${vars.port} is free. Automatic restarts for ${vars.name} are unchanged.`)
        onFreed?.()
      }}
    />
  )
}
