import { t } from '../i18n'
import { CopyButton } from './CopyButton'

/** A shell command to copy, shown with a prompt unless `prompt` is false. */
export function CommandLine({ command, prompt = true }: { command: string; prompt?: boolean }) {
  return (
    <div className="cli-line">
      <code>
        {prompt && <span aria-hidden="true">$ </span>}
        {command}
      </code>
      <CopyButton text={command} label={t('common.copyCommand', { command })} size={13} />
    </div>
  )
}
