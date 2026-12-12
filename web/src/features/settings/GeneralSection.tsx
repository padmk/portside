import { useEffect, useState } from 'react'
import { api } from '../../api/client'
import type { AppsView } from '../../api/types'
import { brand, brandTitle } from '../../brand'
import { useRemote } from '../../state/live'
import { toastError } from '../../state/toasts'
import { CommandLine } from '../../ui/CommandLine'
import { useLoginStart } from '../servers/LoginStart'
import { SettingGroup, SettingRow, SwitchRow, TextRow } from './rows'
import type { SettingsFormState } from './settingsForm'

/** Startup, and the projects folder with the apps that open projects. */
export function GeneralSection({ settings }: { settings: SettingsFormState }) {
  const local = !useRemote()
  const login = useLoginStart({ propose: false })
  const { form, view, set } = settings

  return (
    <div className="settings">
      <SettingGroup id="set-startup" title="Startup">
        {local && login && <SwitchRow id="set-login" label={`Start ${brandTitle} at login`} hint="So your servers come back after a restart." checked={login.on} onChange={login.toggle} busy={login.busy} />}
        {local && !login && (
          <SettingRow id="set-service" label="Login service" hint={`To start ${brandTitle} at login, so your servers come back after a restart:`} stack>
            <CommandLine command={`${brand.name} service install`} />
          </SettingRow>
        )}
        {form && <SwitchRow id="set-restore" label="Bring back running servers after a restart" hint="Servers that were running start again when the daemon comes back." checked={form.restore} onChange={(v) => set('restore', v)} />}
      </SettingGroup>

      <SettingGroup id="set-projects" title="Projects">
        {form && view && <TextRow id="set-root" label="Projects folder" hint="Relative server directories start here." value={form.root} onChange={(v) => set('root', v)} placeholder={view.defaults.root} />}
        {local && <AppPickers />}
      </SettingGroup>
    </div>
  )
}

/** Which editor and terminal "Open in editor" and "Open in Terminal" use on this computer; saved at once. */
function AppPickers() {
  const [apps, setApps] = useState<AppsView | null>(null)
  useEffect(() => {
    api.apps().then(setApps, toastError)
  }, [])
  if (!apps) return null
  const save = (key: 'editor' | 'terminal', value: string) => api.setApp(key, value).then(setApps, toastError)
  const picker = (key: 'editor' | 'terminal', value: string, options: AppsView['editors'], auto: string) => {
    const id = `set-${key}`
    // Keep a value written by hand selectable.
    const all = value && !options.some((o) => o.value === value) ? [{ value, label: value }, ...options] : options
    return (
      <SettingRow id={id} label={key === 'editor' ? 'Editor' : 'Terminal'} hint={key === 'editor' ? 'Used by Open in editor.' : 'Used by Open terminal.'} field>
        <select id={id} className="select" value={value} onChange={(e) => void save(key, e.target.value)} aria-describedby={`${id}-hint`}>
          <option value="">{auto ? `Automatic (${auto})` : 'Automatic'}</option>
          {all.map((o) => (
            <option key={o.value} value={o.value}>
              {o.label}
            </option>
          ))}
        </select>
      </SettingRow>
    )
  }
  return (
    <>
      {picker('editor', apps.editor, apps.editors, apps.autoEditor)}
      {picker('terminal', apps.terminal, apps.terminals, apps.autoTerminal)}
    </>
  )
}
