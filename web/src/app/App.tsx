import { useEffect, useRef, useState } from 'react'
import { Unplug, WifiOff } from 'lucide-react'
import { disconnectRemote } from '../features/remote/actions'
import { ConfigBanners } from '../features/config/ConfigBanners'
import { ConfigDialog } from '../features/config/ConfigDialog'
import { ContainersPage } from '../features/containers/ContainersPage'
import { ConfirmDialog } from '../features/dialogs/ConfirmDialog'
import { ServerDialog } from '../features/dialogs/ServerDialog'
import { Overview } from '../features/overview/Overview'
import { countsOf } from '../features/overview/status'
import { Palette } from '../features/palette/Palette'
import { PortsDialog } from '../features/ports/PortsDialog'
import { ComputersDialog } from '../features/remote/ComputersDialog'
import { SettingsDialog } from '../features/settings/SettingsDialog'
import { ShortcutsDialog } from '../features/settings/ShortcutsDialog'
import { DetailPane } from '../features/servers/DetailPane'
import { DetailRail } from '../features/servers/DetailRail'
import { EmptyState } from '../features/servers/EmptyState'
import { FreePortConfirm } from '../features/servers/FreePort'
import { bulk } from '../features/servers/actions'
import { useLive, type Connection } from '../state/live'
import { closeServer, takeSettingsLink, takeTerminalLink, useContainersPage, useSelectedName } from '../state/route'
import { dismissActionToasts } from '../state/toasts'
import { closeDialog, getUi, openDialog, showTerminal, useUi } from '../state/ui'
import { CommandLine } from '../ui/CommandLine'
import { Toasts } from '../ui/Toasts'
import { brand } from '../brand'
import { Mark } from './Mark'
import { Footer } from './Footer'
import { useShortcuts } from './shortcuts'
import { TopBar } from './TopBar'
import './layout.css'

/** True once the event stream has been down for a moment; a quick reconnect goes unnoticed. */
function useOffline(connection: Connection): boolean {
  const down = connection === 'connecting' || connection === 'reconnecting'
  const [offline, setOffline] = useState(false)
  useEffect(() => {
    if (!down) {
      setOffline(false)
      return
    }
    const id = window.setTimeout(() => setOffline(true), 2000)
    return () => window.clearTimeout(id)
  }, [down])
  return offline
}

export function App() {
  const { state, connection, remote, older } = useLive()
  const { dialog: requested } = useUi()
  const dialog = state || requested?.kind === 'computers' ? requested : null
  const selectedName = useSelectedName()
  const containersPage = useContainersPage()

  const servers = state?.servers ?? []
  const stoppable = servers.filter((v) => v.canStop).length
  const groups = state?.groups ?? []
  const selected = selectedName ? servers.find((s) => s.name === selectedName) : undefined
  const offline = useOffline(connection) && !!state
  const disconnect = (
    <button type="button" className="btn" onClick={() => void disconnectRemote()}>
      <Unplug size={15} aria-hidden="true" />
      Disconnect
    </button>
  )

  useShortcuts(state, selected?.name ?? null)

  useEffect(() => {
    const check = () => {
      if (takeTerminalLink()) showTerminal()
      const settings = takeSettingsLink()
      if (settings) openDialog({ kind: 'settings', ...settings })
    }
    check()
    window.addEventListener('hashchange', check)
    return () => window.removeEventListener('hashchange', check)
  }, [])

  // A link to a server that no longer exists falls back to the overview.
  useEffect(() => {
    if (state && selectedName && !selected) closeServer()
  }, [state, selectedName, selected])

  // Dialogs hold data of the computer they were opened for; switching computers closes them.
  const machine = remote?.peer.dnsName ?? ''
  const shownMachine = useRef(machine)
  useEffect(() => {
    if (shownMachine.current === machine && older === null) return
    shownMachine.current = machine
    dismissActionToasts()
    const open = getUi().dialog
    if (open && open.kind !== 'computers') closeDialog()
  }, [machine, older])

  useEffect(() => {
    const prefix = remote ? `${remote.peer.name} · ` : ''
    if (!state) {
      document.title = `${prefix}${brand.name}`
      return
    }
    const c = countsOf(state.servers)
    const parts = [`● ${c.running}`]
    if (c.crashed) parts.push(`◆ ${c.crashed}`)
    document.title = `${prefix}${parts.join(' ')} · ${brand.name}`
  }, [state, remote])

  return (
    <div className={remote ? 'app app--remote' : 'app'}>
      {state && <TopBar key={`top:${machine}`} servers={servers} docker={state.docker} connection={connection} remote={remote} inDetail={!!selected || containersPage} />}
      {state && <ConfigBanners config={state.config} />}
      {offline && (
        <div className="banner banner--warn" role="status">
          <WifiOff size={16} aria-hidden="true" />
          <div className="body">Daemon unreachable, reconnecting...</div>
        </div>
      )}
      {/* While the daemon is unreachable the last state stays on screen, dimmed and out of reach. */}
      <main className="main" key={`main:${machine}`} inert={offline} data-offline={offline || undefined}>
        {connection === 'retired' ? (
          <div className="boot" role="status">
            <Mark className="boot-mark" />
            <p>
              This dashboard address is no longer in use; reopen the dashboard with <code className="mono">portside open</code>
            </p>
          </div>
        ) : connection === 'unauthorized' ? (
          <div className="boot" role="status">
            <Mark className="boot-mark" />
            <h1 className="boot-title">Sign in to this dashboard</h1>
            <p>For your safety the dashboard opens through a one-time link. Use the menu bar app, or run:</p>
            <code className="mono">portside open</code>
          </div>
        ) : older !== null ? (
          <div className={remote ? 'boot boot--remote' : 'boot'} role="status">
            <Mark className="boot-mark" />
            <h1 className="boot-title">{remote ? `${remote.peer.name} runs ${brand.name} ${older}, too old for this dashboard.` : `The daemon runs version ${older}, older than this page.`}</h1>
            {remote ? (
              <>
                <p>{`Update ${brand.name} on ${remote.peer.name} and restart its daemon there:`}</p>
                <CommandLine command={`${brand.name} daemon restart`} />
                {disconnect}
              </>
            ) : (
              <p>Reload the page to open the dashboard that comes with it.</p>
            )}
          </div>
        ) : !state && remote ? (
          <div className="boot boot--remote" role="status">
            <Mark className="boot-mark" />
            <h1 className="boot-title">{remote.status === 'reconnecting' ? `${remote.peer.name} is not answering. Retrying...` : `Connecting to ${remote.peer.name}...`}</h1>
            {remote.error && <p>{remote.error}</p>}
            {disconnect}
          </div>
        ) : !state ? (
          <div className="boot" role="status">
            <Mark className="boot-mark" />
            <p>{connection === 'connecting' ? 'Connecting...' : 'Cannot reach the daemon. Retrying...'}</p>
          </div>
        ) : containersPage ? (
          <ContainersPage docker={state.docker} />
        ) : servers.length === 0 ? (
          <EmptyState />
        ) : selected ? (
          <div className="detail-layout">
            <DetailRail servers={servers} groups={groups} selected={selected.name} />
            <DetailPane key={selected.name} server={selected} servers={servers} docker={state.docker} />
          </div>
        ) : (
          <Overview servers={servers} groups={groups} groupActions={state.groupActions} />
        )}
      </main>
      {state && <Footer state={state} connection={connection} remote={remote} />}

      {dialog?.kind === 'server' && <ServerDialog key={dialog.edit ?? dialog.mode} mode={dialog.mode} edit={dialog.edit} />}
      {dialog?.kind === 'ports' && <PortsDialog />}
      {dialog?.kind === 'config' && <ConfigDialog />}
      {dialog?.kind === 'settings' && <SettingsDialog />}
      {dialog?.kind === 'shortcuts' && <ShortcutsDialog />}
      {dialog?.kind === 'computers' && <ComputersDialog />}
      {dialog?.kind === 'palette' && state && <Palette state={state} />}
      {dialog?.kind === 'freePort' && <FreePortConfirm key={dialog.name} holder={dialog.holder} server={dialog.name} onClose={closeDialog} />}
      {dialog?.kind === 'stopAll' && (
        <ConfirmDialog
          title="Stop all servers?"
          message={stoppable === 1 ? '1 server is running.' : `${stoppable} servers are running.`}
          confirmLabel="Stop all"
          onConfirm={() => bulk('all', 'stop', { all: true })}
          onClose={closeDialog}
        />
      )}
      <Toasts />
    </div>
  )
}
