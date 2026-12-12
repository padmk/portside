import { Command, Container, FileCog, Keyboard, LayoutGrid, List, Menu as MenuIcon, Network, Play, Plus, Power, Search, Settings, Square } from 'lucide-react'
import { useState } from 'react'
import type { DockerState, RemoteConnection, ServerView } from '../api/types'
import { STATUS_LABEL } from '../ui/statusLabel'
import { closeServer, openContainers } from '../state/route'
import { openAddServer, openDialog } from '../state/ui'
import { Lamp } from '../ui/Lamp'
import { modCombo, paletteKey } from '../ui/keys'
import { Menu, MenuItem, MenuSeparator } from '../ui/Menu'
import { ConfirmDialog } from '../features/dialogs/ConfirmDialog'
import { countsOf } from '../features/overview/status'
import { STATUS_GROUPS, type StatusGroupId } from '../features/overview/status'
import { layoutFor, setFilter, setLayout, toggleStatusFilter, useOverviewState } from '../features/overview/overviewState'
import { bulk, stopAll, stopDaemon } from '../features/servers/actions'
import { containerIssues, containersOf, usesDocker } from '../features/containers/status'
import type { Connection } from '../state/live'
import { ComputersButton, RemotePill } from '../features/remote/RemotePill'
import { brand } from '../brand'
import { filterInputId } from './shortcuts'
import { Mark } from './Mark'

interface Props {
  servers: ServerView[]
  docker?: DockerState
  connection: Connection
  /** The other computer shown, or null for this one. */
  remote: RemoteConnection | null
  /** A server's detail page is open: the filter and layout toggle belong to the overview. */
  inDetail: boolean
}


export function TopBar({ servers, docker, connection, remote, inDetail }: Props) {
  const { filter, status, layoutChoice } = useOverviewState()
  const [confirmStop, setConfirmStop] = useState(false)
  const counts = countsOf(servers)
  const layout = layoutFor(layoutChoice, servers.length)
  // Without an engine and without servers that need one, containers are not part of the picture.
  const showContainers = docker?.status === 'ready' || servers.some(usesDocker)
  // An engine that is off matters only to a server that needs it and is meant to run.
  const containerTrouble =
    docker?.status === 'unavailable'
      ? servers.some((v) => usesDocker(v) && (v.wanted || v.hasProcess))
      : servers.some((v) => containerIssues(v, containersOf(docker, v.name)).length > 0)

  const pickStatus = (id: StatusGroupId) => {
    toggleStatusFilter(id)
    if (inDetail) closeServer()
  }

  return (
    <header className="topbar">
      <a className="brand" href="#" aria-label={brand.name} onClick={(e) => { e.preventDefault(); closeServer() }}>
        <Mark />
        <span className="wordmark">{brand.name}</span>
      </a>
      {remote && <RemotePill remote={remote} />}

      <ul className="counts" aria-label="Servers by status">
        {STATUS_GROUPS.filter((g) => g.id === 'running' || counts[g.id] > 0 || status === g.id).map((g) => (
          <li key={g.id}>
            <button
              type="button"
              className={`count status-text--${g.lamp}`}
              aria-pressed={status === g.id}
              aria-label={`Show only ${STATUS_LABEL[g.id]} servers`}
              title={`Show only ${STATUS_LABEL[g.id]} servers`}
              onClick={() => pickStatus(g.id)}
            >
              <Lamp status={g.lamp} decorative />
              <span className="num count-num">{counts[g.id]}</span>
              <span className="count-label">{STATUS_LABEL[g.id]}</span>
            </button>
          </li>
        ))}
      </ul>
      {(connection === 'connecting' || connection === 'reconnecting') && (
        <span className="conn" role="status">
          <Lamp status="starting" decorative />
          {connection === 'connecting' ? 'Connecting...' : 'Reconnecting...'}
        </span>
      )}

      {!inDetail && (
        <div className="top-view">
          <div className="search-input top-filter">
            <Search size={17} aria-hidden="true" />
            <input
              id={filterInputId}
              className="input"
              type="search"
              value={filter}
              placeholder="Filter servers"
              aria-label="Filter servers"
              onChange={(e) => setFilter(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Escape' && !e.nativeEvent.isComposing) {
                  setFilter('')
                  e.currentTarget.blur()
                }
              }}
            />
            <kbd className="filter-key" aria-hidden="true">/</kbd>
          </div>
          <div className="seg" role="group" aria-label="Layout">
            <button type="button" className="seg-btn" aria-pressed={layout === 'cards'} aria-label="Cards" title="Cards" onClick={() => setLayout('cards')}>
              <LayoutGrid size={17} aria-hidden="true" />
            </button>
            <button type="button" className="seg-btn" aria-pressed={layout === 'list'} aria-label="List" title="List" onClick={() => setLayout('list')}>
              <List size={17} aria-hidden="true" />
            </button>
          </div>
        </div>
      )}
      <div className="top-actions">
        <button type="button" className="btn palette-btn" onClick={() => openDialog({ kind: 'palette' })} aria-label="Command palette" title={`Command palette (${modCombo(paletteKey)})`}>
          <Command size={18} aria-hidden="true" />
          <span aria-hidden="true" className="palette-keys">{modCombo(paletteKey)}</span>
        </button>
        <button type="button" className="btn top-add" aria-label="Add server" title="Add server" onClick={() => openAddServer()}>
          <Plus size={17} aria-hidden="true" />
          <span>Add</span>
        </button>
        {!remote && <ComputersButton />}
        {showContainers && (
          <button type="button" className="icon-btn icon-btn--boxed top-containers" aria-label="Containers" title="Containers" onClick={openContainers}>
            <Container size={18} />
            {containerTrouble && <span className="top-dot" aria-hidden="true" />}
          </button>
        )}
        <Menu label="Menu" trigger={<MenuIcon size={19} />} className="icon-btn icon-btn--boxed">
          <MenuItem icon={<Plus size={16} />} onSelect={() => openAddServer()}>Add server</MenuItem>
          <MenuItem icon={<Play size={16} />} onSelect={() => void bulk('all', 'start', { all: true })}>Start all</MenuItem>
          <MenuItem icon={<Square size={15} />} onSelect={() => stopAll(servers)}>Stop all</MenuItem>
          <MenuSeparator />
          <MenuItem icon={<Network size={16} />} onSelect={() => openDialog({ kind: 'ports' })}>Ports</MenuItem>
          <MenuItem icon={<Container size={16} />} onSelect={openContainers}>Containers</MenuItem>
          <MenuItem icon={<FileCog size={16} />} onSelect={() => openDialog({ kind: 'config' })}>Edit config</MenuItem>
          <MenuSeparator />
          <MenuItem icon={<Settings size={16} />} onSelect={() => openDialog({ kind: 'settings' })}>Settings</MenuItem>
          <MenuItem icon={<Keyboard size={16} />} onSelect={() => openDialog({ kind: 'shortcuts' })}>Keyboard shortcuts</MenuItem>
          {!remote && (
            <>
              <MenuSeparator />
              <MenuItem icon={<Power size={16} />} danger onSelect={() => setConfirmStop(true)}>Stop daemon</MenuItem>
            </>
          )}
        </Menu>
      </div>
      {confirmStop && (
        <ConfirmDialog
          title="Stop the daemon?"
          message={`Servers keep running, and this dashboard goes offline until the daemon is started again. \`${brand.name} daemon stop --all\` stops the servers too.`}
          confirmLabel="Stop daemon"
          onConfirm={() => stopDaemon()}
          onClose={() => setConfirmStop(false)}
        />
      )}
    </header>
  )
}
