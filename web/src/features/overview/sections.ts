import type { ServerView } from '../../api/types'
import { groupOf, type StatusGroupId } from './status.ts'

export interface Section {
  /** Group name, or null for servers without a group. */
  group: string | null
  /** Every server of the group, for counts and group actions. */
  all: ServerView[]
  /** The servers that pass the current filters. */
  shown: ServerView[]
  titled: boolean
  collapsed: boolean
}

function matches(v: ServerView, q: string): boolean {
  const text = [v.name, v.group, v.cmd, v.dirDisplay, v.url, v.alias, v.forwardedFrom]
  return text.some((s) => typeof s === 'string' && s.toLowerCase().includes(q))
    || (v.port > 0 && String(v.port).includes(q))
    || !!v.listenPorts?.some((port) => String(port).includes(q))
}

export function buildSections(servers: ServerView[], groups: string[], filter = '', status: StatusGroupId | null = null, collapsed?: Set<string>): Section[] {
  const q = filter.trim().toLowerCase()
  const byGroup = new Map<string, Section>()
  // Without headings there is no toggle to reopen a saved fold.
  const titled = servers.some((s) => s.group)
  const create = (group: string | null): Section => ({
    group, all: [], shown: [], titled, collapsed: titled && !!collapsed?.has(group ?? ''),
  })
  const other = create(null)
  function sectionFor(group: string) {
    let section = byGroup.get(group)
    if (!section) {
      section = create(group)
      byGroup.set(group, section)
    }
    return section
  }

  // Configured groups first, then other names in encounter order, then ungrouped.
  for (const group of groups) if (group) sectionFor(group)
  for (const server of servers) {
    const section = server.group ? sectionFor(server.group) : other
    section.all.push(server)
    if ((!status || groupOf(server) === status) && (!q || matches(server, q))) section.shown.push(server)
  }
  return [...byGroup.values(), other].filter((s) => s.shown.length > 0)
}

export function visibleServers(sections: Section[]): ServerView[] {
  return sections.flatMap((s) => s.collapsed ? [] : s.shown)
}
