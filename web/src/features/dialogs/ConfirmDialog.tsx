import { useState } from 'react'
import { useT } from '../../i18n'
import { Dialog } from '../../ui/Dialog'
import { toastError } from '../../state/toasts'

interface Props {
  title: string
  message: string
  confirmLabel: string
  danger?: boolean
  /** Runs the action; the dialog then closes, unless it returns false (it then shows something else). */
  onConfirm: () => Promise<unknown> | unknown
  onClose: () => void
}

export function ConfirmDialog({ title, message, confirmLabel, danger = true, onConfirm, onClose }: Props) {
  const t = useT()
  const [busy, setBusy] = useState(false)
  // While the action runs the dialog stays, so its result is not lost.
  const close = () => {
    if (!busy) onClose()
  }
  const confirm = async () => {
    setBusy(true)
    try {
      if ((await onConfirm()) === false) {
        setBusy(false)
        return
      }
      onClose()
    } catch (e) {
      toastError(e)
      setBusy(false)
    }
  }
  return (
    <Dialog
      title={title}
      size="sm"
      onClose={close}
      footer={
        <>
          <button type="button" className="btn" disabled={busy} onClick={close}>
            {t('common.cancel')}
          </button>
          <button type="button" className={`btn ${danger ? 'btn--danger' : 'btn--primary'}`} disabled={busy} onClick={confirm} data-autofocus>
            {confirmLabel}
          </button>
        </>
      }
    >
      <p className="confirm-text">{message}</p>
    </Dialog>
  )
}
