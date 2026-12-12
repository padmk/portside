import type { ServerView } from '../../api/types'
import { formatRunTime } from './format'

/** Marks a server its schedule starts, with the next run; the hint has the expression and the latest run. */
export function ScheduleBadge({ server: v, now = Date.now() }: { server: ServerView; now?: number }) {
  if (!v.schedule) return null
  const last = v.lastRun ? `Last scheduled run: ${formatRunTime(v.lastRun, now)}.` : ''
  return (
    <span className="chip" title={[`Starts on the schedule ${v.schedule} (local time), unless it is already running.`, last].filter(Boolean).join(' ')}>
      {v.nextRun ? `next ${formatRunTime(v.nextRun, now)}` : 'scheduled'}
    </span>
  )
}
