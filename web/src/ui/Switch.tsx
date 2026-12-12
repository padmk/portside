import type { ButtonHTMLAttributes } from 'react'

type Props = Omit<ButtonHTMLAttributes<HTMLButtonElement>, 'type' | 'role' | 'onChange' | 'onClick'> & {
  checked: boolean
  onChange: (checked: boolean) => void
}

/** An on/off button (`role="switch"`): the track, then its children (a label, a spinner). `className` sets its look, `.switch` by default. */
export function Switch({ checked, onChange, className = 'switch', children, ...rest }: Props) {
  return (
    <button type="button" role="switch" className={className} aria-checked={checked} onClick={() => onChange(!checked)} {...rest}>
      <span className="track" aria-hidden="true" />
      {children}
    </button>
  )
}
