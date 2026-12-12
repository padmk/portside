import type { DisplayStatus } from '../api/types'

/** The name each displayed status is shown with. */
export const STATUS_LABEL: Record<DisplayStatus, string> = {
  running: 'running',
  unready: 'not responding',
  starting: 'starting',
  stopping: 'stopping',
  crashed: 'crashed',
  blocked: 'blocked',
  stopped: 'stopped',
  exited: 'exited',
  done: 'done',
  external: 'external',
}
