import type { ServerView } from '../../api/types'

/** Marks a temporary copy of a configured server that runs in another worktree. */
export function TemporaryBadge({ server: v }: { server: ServerView }) {
  if (!v.temporary) return null
  return (
    <span className="chip chip--info" title={`Temporary copy of ${v.origin ?? ''} running in ${v.worktree ?? ''}. Stopping it removes it; the config file is not changed.`}>
      worktree
    </span>
  )
}
