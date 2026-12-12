import { useT } from '../i18n'
import type { DisplayStatus } from '../api/types'

interface LampProps {
  status: DisplayStatus
  /** Replaces the status name as the accessible label and tooltip. */
  label?: string
  className?: string
  decorative?: boolean
  large?: boolean
}

export function Lamp({ status, label, className = '', decorative, large }: LampProps) {
  const t = useT()
  const text = label ?? t(`status.${status}`)
  return (
    <span
      className={`lamp lamp--${status}${large ? ' lamp--lg' : ''} ${className}`}
      role={decorative ? undefined : 'img'}
      aria-hidden={decorative || undefined}
      aria-label={decorative ? undefined : text}
      title={text}
    />
  )
}
