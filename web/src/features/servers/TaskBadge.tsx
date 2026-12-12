import type { ServerView } from '../../api/types'

/** Marks a task (`oneshot = true`), which runs to completion instead of serving. */
export function TaskBadge({ server: v }: { server: ServerView }) {
  if (!v.oneshot) return null
  return (
    <span className="chip" title="Runs to completion. Every start runs it again, and servers that depend on it start once it exits with code 0.">
      task
    </span>
  )
}
