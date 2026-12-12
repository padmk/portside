import type { ServerView } from '../../api/types'
import { t } from '../../i18n'

/**
 * The line that explains a server's state beyond its status name: the
 * daemon's note, the exit code of a crash, or the computer its port is
 * forwarded from. Empty when the status says it all.
 */
export function serverNote(v: ServerView): string {
  const status = v.display
  if (v.note && v.note.toLowerCase() !== status) return v.note
  if (status === 'crashed' && v.exitCode !== undefined) return `exited with code ${v.exitCode}`
  if (v.forwardedFrom && !v.hasProcess) return t('banner.forwardedFrom', { port: v.port, computer: v.forwardedFrom })
  return ''
}

/** A running server with a note is not working as it should, for example not listening on its port. */
export const isDegraded = (v: ServerView, note: string) => v.status === 'running' && note !== ''
