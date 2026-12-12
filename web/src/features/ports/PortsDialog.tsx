import { useCallback, useEffect, useState } from 'react'
import { Loader2, RefreshCw, OctagonX } from 'lucide-react'
import { api } from '../../api/client'
import type { ListenerView } from '../../api/types'
import { closeDialog } from '../../state/ui'
import { selectServer } from '../../state/route'
import { toast, toastError } from '../../state/toasts'
import { Dialog } from '../../ui/Dialog'
import { FreePortConfirm } from '../servers/FreePort'
import { showContainer } from '../containers/ContainerStrip'
import { pickContainer } from '../../state/ui'
import { openContainers } from '../../state/route'
import './ports.css'

export function PortsDialog() {
  const [rows, setRows] = useState<ListenerView[] | null>(null)
  const [loading, setLoading] = useState(false)
  const [kill, setKill] = useState<ListenerView | null>(null)

  const load = useCallback(async () => {
    setLoading(true)
    try {
      setRows((await api.listeners()).listeners)
    } catch (e) {
      toastError(e)
      setRows((r) => r ?? [])
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    void load()
  }, [load])

  return (
    <Dialog
      title="Listening ports"
      size="lg"
      onClose={closeDialog}
      footer={
        <>
          <span className="foot-note">{rows ? `Listening ports: ${rows.length}` : ''}</span>
          <span className="foot-spacer" />
          <button type="button" className="btn" disabled={loading} onClick={load}>
            <RefreshCw size={14} className={loading ? 'spin' : undefined} aria-hidden="true" />
            Refresh
          </button>
        </>
      }
    >
      {rows === null ? (
        <p className="scan-state"><Loader2 size={15} className="spin" aria-hidden="true" /> Loading...</p>
      ) : rows.length === 0 ? (
        <p className="empty-note">Nothing is listening.</p>
      ) : (
        <table className="ports">
          <thead>
            <tr>
              <th scope="col">Port</th>
              <th scope="col">Process</th>
              <th scope="col">PID</th>
              <th scope="col">Directory</th>
              <th scope="col">Owner</th>
              <th scope="col"><span className="sr-only">Kill</span></th>
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={`${r.pid}:${r.port}`}>
                <td><span className="chip chip--mono">{r.port}</span></td>
                <td className="proc">{r.command}</td>
                <td className="num">{r.pid}</td>
                <td className="cwd mono" title={r.cwd}>{r.cwdDisplay || '–'}</td>
                <td>
                  <Owner row={r} />
                </td>
                <td className="kill">
                  <span title={r.protected ? `Protected: ${r.protected}` : undefined}>
                    <button
                      type="button"
                      className="btn btn--danger"
                      disabled={!!r.protected}
                      aria-label={`Kill ${r.command} on port ${r.port}`}
                      onClick={() => setKill(r)}
                    >
                      <OctagonX size={13} aria-hidden="true" />
                      Kill
                    </button>
                  </span>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {kill && (
        <FreePortConfirm
          key={`${kill.pid}:${kill.port}`}
          holder={kill}
          // Whatever the answer, the list shows the ports as they are now.
          onClose={() => {
            setKill(null)
            void load()
          }}
          onFreed={() => toast(`Killed ${kill.command} on port ${kill.port}`)}
        />
      )}
    </Dialog>
  )
}

function Owner({ row }: { row: ListenerView }) {
  const link = (name: string) => (
    <button
      type="button"
      className="link"
      onClick={() => {
        selectServer(name)
        closeDialog()
      }}
    >
      {name}
    </button>
  )
  const ct = row.container
  if (ct)
    return (
      <span className="chip chip--info">
        container{' '}
        <button
          type="button"
          className="link"
          onClick={() => {
            closeDialog()
            if (ct.server) showContainer(ct.server, ct.name)
            else {
              pickContainer('', ct.name)
              openContainers()
            }
          }}
        >
          {ct.service ?? ct.name}
        </button>
        {ct.server && <> ({link(ct.server)})</>}
      </span>
    )
  if (row.managed && row.server) return <span className="chip chip--ok">managed {link(row.server)}</span>
  if (row.server) return <span className="chip chip--warn">blocks {link(row.server)}</span>
  return <span className="chip">unmanaged</span>
}
