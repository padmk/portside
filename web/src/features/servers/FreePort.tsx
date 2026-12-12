import { useState } from 'react'
import type { Listener } from '../../api/types'
import { t } from '../../i18n'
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
    ? [t('free.busyTitle', vars), t('free.busyBody', vars), t('free.force')]
    : server
      ? [t('free.title', vars), t('free.body', vars), t('free.action')]
      : [t('ports.confirmTitle', vars), t('ports.confirmBody', vars), t('ports.kill')]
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
        if (server) toast(t('free.freed', vars))
        onFreed?.()
      }}
    />
  )
}
