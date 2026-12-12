import { FolderSearch, Plus } from 'lucide-react'
import { useLive } from '../../state/live'
import { openAddServer } from '../../state/ui'
import { Mark } from '../../app/Mark'
import { brand, brandTitle } from '../../brand'
import { CommandLine } from '../../ui/CommandLine'
import { AgentSetup } from '../agents/AgentSetup'
import { LoginStartSwitch, useLoginStart } from './LoginStart'

/** path as one shell word, with a leading ~/ left outside the quotes for the shell to expand. */
function shellWord(path: string): string {
  if (/^[\w./~-]+$/.test(path)) return path
  const home = path.startsWith('~/') ? '~/' : ''
  return `${home}'${path.slice(home.length).replaceAll("'", `'\\''`)}'`
}

/**
 * Scanning the current folder, and the configured projects folder unless that is the home folder
 * or has a backslash, which fish reads as an escape even in single quotes.
 */
function commands(root: string | undefined): string[] {
  const out = [`${brand.name} scan --add`]
  if (root && root !== '~' && !root.includes('\\')) out.push(`${brand.name} scan ${shellWord(root)} --add`)
  return out
}

export function EmptyState() {
  const { state, remote } = useLive()
  // The command line acts on this computer, not on a connected one.
  const local = !remote
  // Starting at login applies to this computer, so it is offered only for it.
  const login = useLoginStart()
  return (
    <div className="empty">
      <Mark className="empty-mark" />
      <h1>No servers yet</h1>
      <p>Run your dev servers from one place, keep their ports apart and reach each one at name.localhost.</p>
      <div className="empty-actions">
        <button type="button" className="btn btn--primary btn--lg" onClick={() => {
            if (local) login?.confirm()
            openAddServer('discover')
          }}>
          <FolderSearch size={15} aria-hidden="true" />
          Find projects
        </button>
        <button type="button" className="btn btn--lg" onClick={() => {
            if (local) login?.confirm()
            openAddServer('manual')
          }}>
          <Plus size={15} aria-hidden="true" />
          Add manually
        </button>
      </div>
      {local && login && <LoginStartSwitch login={login} id="empty-login-why" className="empty-login" />}
      {local && (
        <section className="empty-agents" aria-labelledby="empty-agents">
          <h2 id="empty-agents">Coding agents</h2>
          <p>The MCP server and the skill let Claude Code and Codex find, start and debug your servers.</p>
          <AgentSetup />
        </section>
      )}
      {local && (
        <div className="empty-cli">
          <p>Or use the command line:</p>
          {commands(state?.config.root).map((c) => (
            <CommandLine key={c} command={c} />
          ))}
          {!login && (
            <>
              <p>{`To start ${brandTitle} at login, so your servers come back after a restart:`}</p>
              <CommandLine command={`${brand.name} service install`} />
            </>
          )}
        </div>
      )}
    </div>
  )
}
