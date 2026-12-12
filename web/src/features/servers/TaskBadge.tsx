import type { ServerView } from '../../api/types'
import { t } from '../../i18n'

/** Marks a task (`oneshot = true`), which runs to completion instead of serving. */
export function TaskBadge({ server: v }: { server: ServerView }) {
  if (!v.oneshot) return null
  return (
    <span className="chip" title={t('badge.taskHint')}>
      {t('badge.task')}
    </span>
  )
}
