import type { ServerView } from '../../api/types'

/** Marks a server that restarts when its watched files change; the hint lists the patterns. */
export function WatchBadge({ server: v }: { server: ServerView }) {
  if (!v.watch?.length) return null
  return (
    <span className="chip" title={`Restarts when files matching ${v.watch.join(', ')} change.`}>
      watching
    </span>
  )
}
