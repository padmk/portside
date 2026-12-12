import type { ContainerView, DisplayStatus, DockerState, ServerView } from '../../api/types'

/** An exited container that failed rather than finished or was stopped; the daemon decides. */
export const failed = (c: ContainerView) => !!c.failed

/** The lamp and label a container is shown with. Health refines a running container. */
export function containerStatus(c: ContainerView): { lamp: DisplayStatus; label: string } {
  switch (c.state) {
    case 'running':
      if (c.health === 'unhealthy') return { lamp: 'crashed', label: 'unhealthy' }
      if (c.health === 'starting') return { lamp: 'starting', label: 'checking health' }
      return { lamp: 'running', label: 'running' }
    case 'restarting':
      return { lamp: 'starting', label: 'restarting' }
    case 'removing':
      return { lamp: 'stopping', label: 'removing' }
    case 'paused':
      return { lamp: 'stopped', label: 'paused' }
    case 'created':
      return { lamp: 'stopped', label: 'created' }
    case 'dead':
      return { lamp: 'crashed', label: 'dead' }
    default:
      return failed(c) ? { lamp: 'crashed', label: 'crashed' } : { lamp: 'exited', label: 'stopped' }
  }
}

type JobKind = NonNullable<ContainerView['job']>['kind']

/** What each compose job is called, and what it shows while it runs. */
export const JOB_LABEL: Record<JobKind, { name: string; running: string }> = {
  pull: { name: 'Pull and recreate', running: 'Pulling and recreating...' },
  start: { name: 'Start project', running: 'Starting project...' },
  stop: { name: 'Stop project', running: 'Stopping project...' },
  down: { name: 'Remove containers', running: 'Removing containers...' },
  recreate: { name: 'Recreate', running: 'Recreating the service...' },
  rebuild: { name: 'Rebuild', running: 'Building the image and recreating the service...' },
}

export const isRunning = (c: ContainerView) => c.state === 'running' || c.state === 'restarting' || c.state === 'paused'

/** The containers that belong to a server. */
export const containersOf = (docker: DockerState | undefined, server: string) =>
  docker?.containers.filter((c) => c.server === server || c.sharedWith?.includes(server)) ?? []

/**
 * Containers that need attention for a server (unhealthy, restarting, or
 * failed while it ran); the daemon decides.
 */
export const containerIssues = (v: ServerView, containers: ContainerView[]): ContainerView[] =>
  containers.filter((c) => c.issueFor?.includes(v.name))

/** A server whose command runs containers, so the engine being down matters to it. */
export const usesDocker = (v: ServerView) => /\b(docker|docker-compose|podman)\b/.test(v.cmd)

/** The short name a container goes by: its compose service, else its name. */
export const shortName = (c: ContainerView) => c.service || c.name
