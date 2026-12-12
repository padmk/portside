import type { ReactNode } from 'react'
import { TextField } from '../../ui/TextField'
import { HOOKS, type Form, type Hook } from './serverForm'

/** What a server gets for a field it leaves empty: the top-level setting, or its default. */
export interface Inherited {
  stopTimeout: string
  memoryLimit: string
  unreadyAfter: string
  umask: string
  onCrash: string
  onUnready: string
  onRecover: string
}

interface Props {
  form: Form
  set: <K extends keyof Form>(k: K, v: Form[K]) => void
  inherited: Inherited
  open: boolean
  onToggle: (open: boolean) => void
}

const HOOK_LABEL: Record<Hook, string> = { onCrash: 'On crash', onUnready: 'When not responding', onRecover: 'On recovery' }

type TextKey = 'readyLog' | 'readyAfter' | 'stopTimeout' | 'memoryLimit' | 'schedule' | 'umask' | 'open' | 'icon' | 'projects' | 'unreadyAfter'
const INHERITED = ['stopTimeout', 'memoryLimit', 'unreadyAfter', 'umask'] as const
const isInherited = (k: TextKey): k is (typeof INHERITED)[number] => (INHERITED as readonly string[]).includes(k)

/** The server keys most entries leave alone, grouped in a disclosure below the common fields. */
export function AdvancedFields({ form, set, inherited, open, onToggle }: Props) {
  const task = form.oneshot
  const field = (k: TextKey, label: string, hint: string, placeholder?: string) => (
    <TextField id={`f-${k}`} label={label} hint={hint} value={form[k]} onChange={(v) => set(k, v)} placeholder={placeholder ?? (isInherited(k) ? inherited[k] : undefined)} />
  )
  return (
    <details className="advanced" open={open} onToggle={(e) => onToggle(e.currentTarget.open)}>
      <summary>Advanced</summary>
      <div className="advanced-body">
        {!task && (
          <Group legend="Readiness">
            {field('readyLog', 'Ready when a line matches', 'Regular expression for a whole line of output.', 'Listening on')}
            {field('readyAfter', 'Ready after', 'How long the process must run first, such as 10s.', '10s')}
          </Group>
        )}

        <Group legend="Lifecycle and limits">
          {field('stopTimeout', 'Stop timeout', 'How long to wait after Ctrl-C, such as 30s.')}
          {field('memoryLimit', 'Memory limit', 'Such as 2GB; 0 turns the inherited limit off.')}
          <div className="field">
            <label className="check">
              <input type="checkbox" checked={form.enabled} onChange={(e) => set('enabled', e.target.checked)} aria-describedby="f-enabled-hint" />
              Enabled
            </label>
            <span className="hint" id="f-enabled-hint">Off: left out of --all, restore and the schedule.</span>
          </div>
        </Group>

        <Group legend="Schedule and file watching">
          {field('schedule', 'Schedule (cron)', 'Local time, such as 30 2 * * * for 02:30 every day.', '0 9 * * mon-fri')}
          <div className="field">
            <label htmlFor="f-watch">Restart when these files change</label>
            <textarea id="f-watch" className="textarea textarea--mono" rows={2} value={form.watch} onChange={(e) => set('watch', e.target.value)} spellCheck={false} placeholder="src/**/*.py" aria-describedby="f-watch-hint" />
            <span className="hint" id="f-watch-hint">One pattern per line, relative to the directory, such as src/**/*.py.</span>
          </div>
        </Group>

        <Group legend="Hook commands">
          {HOOKS.map((h) => (
            <HookField key={h} hook={h} label={HOOK_LABEL[h]} value={form[h]} inherited={inherited[h]} onChange={(v) => set(h, v)} />
          ))}
          {!task && field('unreadyAfter', 'Not responding after', 'How long a running server must not answer before the command runs.')}
        </Group>

        <Group legend="Environment and tools">
          <div className="field">
            <label htmlFor="f-wrap">Tool environment</label>
            <div className="inline">
              <select id="f-wrap" className="select" value={form.wrap} onChange={(e) => set('wrap', e.target.value as Form['wrap'])}>
                <option value="auto">Detect (direnv, devbox, mise, fnm, nvm)</option>
                <option value="none">None</option>
                <option value="custom">Command prefix</option>
              </select>
              {form.wrap === 'custom' && (
                <input className="input input--mono" aria-label="Command prefix" value={form.wrapCmd} onChange={(e) => set('wrapCmd', e.target.value)} placeholder="nix develop -c" spellCheck={false} />
              )}
            </div>
          </div>
          {field('umask', 'umask', 'Mode mask for files servers create, such as 0007.')}
          <div className="field">
            <label className="check">
              <input type="checkbox" checked={form.lan} onChange={(e) => set('lan', e.target.checked)} aria-describedby="f-lan-hint" />
              Meant to be reachable from other devices
            </label>
            <span className="hint" id="f-lan-hint">Listening on the network is then not pointed out.</span>
          </div>
        </Group>

        <Group legend="Dashboard and containers">
          {field('open', 'Open path', 'Appended to the URL, such as /admin.', '/admin')}
          {field('icon', 'Icon', 'Relative to the directory or absolute; detected by default.', 'public/favicon.svg')}
          {field('projects', 'Compose projects', 'Names separated by spaces, attached to this server.', 'shop-db')}
        </Group>
      </div>
    </details>
  )
}

function Group({ legend, children }: { legend: string; children: ReactNode }) {
  return (
    <fieldset className="field advanced-group">
      <legend className="label">{legend}</legend>
      <div className="grid-2">{children}</div>
    </fieldset>
  )
}

/** A hook command: empty inherits the top-level one; "None" turns it off for this server. */
function HookField({ hook, label, value, inherited, onChange }: { hook: Hook; label: string; value?: string; inherited: string; onChange: (v?: string) => void }) {
  const off = value === ''
  const id = `f-${hook}`
  return (
    <div className="field">
      <label htmlFor={id}>{label}</label>
      <input id={id} className="input input--mono" value={value ?? ''} disabled={off} onChange={(e) => onChange(e.target.value.trim() === '' ? undefined : e.target.value)} placeholder={off ? 'none' : inherited} spellCheck={false} autoComplete="off" />
      <label className="check hint">
        <input type="checkbox" checked={off} onChange={(e) => onChange(e.target.checked ? '' : undefined)} aria-label={`${label}: None for this server`} />
        None for this server
      </label>
    </div>
  )
}
