import { FileCog, FolderOpen } from 'lucide-react'
import { brand } from '../../brand'
import { useLive, useRemote } from '../../state/live'
import { openDialog } from '../../state/ui'
import { EnvEditor } from '../../ui/EnvEditor'
import { openOnDesktop } from '../servers/actions'
import { SettingGroup, SettingRow, SwitchRow, TextRow } from './rows'
import type { SettingsForm, SettingsFormState } from './settingsForm'

/** The Settings sections that edit the config file's top-level keys only. */
export type ConfigSection = 'servers' | 'events' | 'environment' | 'advanced'

type TextKey = Exclude<{ [K in keyof SettingsForm]: SettingsForm[K] extends string ? K : never }[keyof SettingsForm], 'path'>

/** `leave` runs a step that closes Settings, after asking about unsaved changes. */
export function ConfigSectionPanel({ section, settings, leave }: { section: ConfigSection; settings: SettingsFormState; leave: (go: () => void) => void }) {
  const live = useLive().state
  const local = !useRemote()
  const { form, view, set } = settings
  if (!form || !view) return null
  const d = view.defaults
  const text = (k: TextKey, label: string, hint?: string, placeholder?: string) => (
    <TextRow id={`set-${k}`} label={label} hint={hint} value={form[k]} onChange={(v) => set(k, v)} placeholder={placeholder ?? (String(d[k] || '') || 'none')} />
  )

  switch (section) {
    case 'servers':
      return (
        <div className="settings">
          <p className="set-intro">Defaults for every server. A server sets its own in its Advanced settings.</p>
          <SettingGroup id="set-run" title="Stopping and restarts">
            {text('stopTimeout', 'Stop timeout', 'How long to wait after Ctrl-C, such as 30s.')}
            {text('memoryLimit', 'Memory limit', 'Per server, such as 2GB. A server over it is stopped as a crash.')}
          </SettingGroup>
          <SettingGroup id="set-docker" title="Docker">
            {text('dockerStart', 'Start Docker command', 'Such as colima start. Empty: the engine of the active Docker context.', 'Automatic')}
          </SettingGroup>
        </div>
      )
    case 'events':
      return (
        <div className="settings">
          <SettingGroup id="set-alerts" title="Notifications">
            <SwitchRow id="set-notify" label="Desktop notifications" hint="Crashes, container problems and devices connecting." checked={form.notify} onChange={(v) => set('notify', v)} />
            {text('unreadyAfter', 'Not responding after', 'How long a running server must not answer before the command runs.')}
          </SettingGroup>
          <SettingGroup id="set-hooks" title="Commands on events" note={`Commands run with sh -c and get the event in ${brand.name.toUpperCase()}_* variables (see Hook commands in the configuration docs).`}>
            {text('onCrash', 'On crash', 'After a server crashed and its restarts gave up.')}
            {text('onUnready', 'When not responding', 'When a running server stops answering.')}
            {text('onRecover', 'On recovery', 'When a reported server is ready again.')}
          </SettingGroup>
        </div>
      )
    case 'environment':
      return (
        <div className="settings">
          <p className="set-intro">What every server gets in its shell. A server adds its own variables in its settings.</p>
          <SettingGroup id="set-shell" title="Shell">
            {text('shell', 'Shell', 'Runs each command as <shell> -c <cmd>.')}
            <SwitchRow id="set-loginEnv" label="Use the login shell's environment" hint="Off: servers get the daemon's own environment." checked={form.loginEnv} onChange={(v) => set('loginEnv', v)} />
            {text('umask', 'umask', 'Mode mask for files servers create, such as 0007.', "daemon's")}
          </SettingGroup>
          <SettingGroup id="set-vars" title="Variables">
            <SettingRow id="set-path" label="PATH folders" hint="One per line, put in front of PATH for every server." field>
              <textarea id="set-path" className="textarea textarea--mono" rows={2} value={form.path} onChange={(e) => set('path', e.target.value)} spellCheck={false} placeholder="/opt/homebrew/opt/node@24/bin" aria-describedby="set-path-hint" />
            </SettingRow>
            <div className="set-row set-row--stack">
              <EnvEditor legend="Environment variables for every server" rows={form.env} onChange={(rows) => set('env', rows)} />
            </div>
          </SettingGroup>
        </div>
      )
    case 'advanced':
      return (
        <div className="settings">
          <SettingGroup id="set-daemon" title="Daemon">
            {text('port', 'Dashboard port', `Now ${live?.daemon.port ?? ''}. Empty: chosen by the daemon. Applies after a daemon restart.`, 'Automatic')}
            {local && (
              <SettingRow id="set-computers" label="Computers" hint="Sharing this computer with your other devices, and connecting to them.">
                <button type="button" className="btn btn--sm" onClick={() => leave(() => openDialog({ kind: 'computers' }))}>
                  Open Computers
                </button>
              </SettingRow>
            )}
          </SettingGroup>
          <SettingGroup id="set-files" title="Files">
            <SettingRow id="set-config" label="Config file" hint={<code className="set-path">{live?.config.pathDisplay}</code>}>
              <div className="set-actions">
                <button type="button" className="btn btn--sm" onClick={() => leave(() => openDialog({ kind: 'config' }))}>
                  <FileCog size={14} aria-hidden="true" />
                  Edit
                </button>
                {local && (
                  <button type="button" className="btn btn--sm" onClick={() => openOnDesktop('config')}>
                    Open in editor
                  </button>
                )}
              </div>
            </SettingRow>
            {local && (
              <SettingRow id="set-logs" label="Server logs" hint="One file per server.">
                <button type="button" className="btn btn--sm" onClick={() => openOnDesktop('logs')}>
                  <FolderOpen size={14} aria-hidden="true" />
                  Show folder
                </button>
              </SettingRow>
            )}
          </SettingGroup>
        </div>
      )
  }
}
