import type { ServerView } from '../../api/types'
import { ServerNetworkBadge } from './NetworkBadge'
import { ScheduleBadge } from './ScheduleBadge'
import { TaskBadge } from './TaskBadge'
import { TemporaryBadge } from './TemporaryBadge'

/** The chips a server's card and list row show next to its name, in order. */
export function ServerBadges({ server: v, now }: { server: ServerView; now: number }) {
  return (
    <>
      {v.stale && <span className="chip chip--warn" title="The config changed since this process started. Restart to apply it.">config changed</span>}
      {!v.enabled && <span className="chip">disabled</span>}
      <TaskBadge server={v} />
      <ScheduleBadge server={v} now={now} />
      <TemporaryBadge server={v} />
      <ServerNetworkBadge server={v} />
    </>
  )
}
