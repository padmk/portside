import { api } from '../../api/client'
import type { ContainerView } from '../../api/types'
import { run } from '../servers/actions'

/** Busy key of a container, shared by every control that acts on it. */
export const busyKey = (name: string) => `container:${name}`

// A name follows a recreation for logs and jobs. An action targets only the container shown.
export const containerAction = (c: ContainerView, action: 'start' | 'stop' | 'restart') =>
  run(busyKey(c.name), () => api.containerAction(c.id, action))

export const recreate = (c: ContainerView, build: boolean, pull = false) => run(busyKey(c.name), () => api.recreate(c.id, build, pull))

export const dismissJob = (name: string) => run(busyKey(name), () => api.dismissJob(name))

export const startEngine = () => run('docker:start', () => api.startEngine())

export const projectBusyKey = (project: string) => `project:${project}`

export const projectAction = (id: string, project: string, action: 'start' | 'stop' | 'down', confirm = false) =>
  run(projectBusyKey(project), () => api.projectAction(id, action, confirm))
