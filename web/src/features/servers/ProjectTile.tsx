import { useState } from 'react'
import { api } from '../../api/client'
import type { ServerView } from '../../api/types'
import { initials, projectColor } from './format'

interface Props {
  server: Pick<ServerView, 'name' | 'hasIcon'>
  size?: number
}

/** The project's own icon when it has one, else a tile with initials tinted from the theme's project colors. */
export function ProjectTile({ server, size = 32 }: Props) {
  return (
    <span
      className="tile"
      style={{ width: size, height: size, ['--tile' as string]: `var(--project-${projectColor(server.name)})`, fontSize: Math.max(12, size * 0.36) }}
      aria-hidden="true"
    >
      {server.hasIcon ? <ProjectIcon key={server.name} name={server.name} size={size} /> : initials(server.name)}
    </span>
  )
}

// A failed load lasts only while this server advertises the same icon.
function ProjectIcon({ name, size }: { name: string; size: number }) {
  const [failed, setFailed] = useState(false)
  if (failed) return initials(name)
  return <img src={api.iconUrl(name)} alt="" width={size} height={size} onError={() => setFailed(true)} loading="lazy" />
}
