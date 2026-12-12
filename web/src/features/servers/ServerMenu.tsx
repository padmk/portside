import { useState } from 'react'
import { Code2, Eraser, FileText, FolderOpen, MoreHorizontal, Pencil, Power, SquareTerminal, Trash2 } from 'lucide-react'
import type { ServerView } from '../../api/types'
import { useRemote } from '../../state/live'
import { openDialog } from '../../state/ui'
import { Menu, MenuItem, MenuSeparator } from '../../ui/Menu'
import { ConfirmDialog } from '../dialogs/ConfirmDialog'
import { clearScrollback, openOnDesktop, removeServer, removeTemporary, setEnabled } from './actions'

/** Overflow actions for one server: open it on the desktop, edit, disable, clear its output, remove. */
export function ServerMenu({ server: v, className = 'icon-btn' }: { server: ServerView; className?: string }) {
  const [confirm, setConfirm] = useState<'remove' | 'clear' | null>(null)
  // Desktop actions would act on the other computer's screen.
  const local = !useRemote()
  return (
    <>
      <Menu label="More actions" trigger={<MoreHorizontal size={18} />} className={className}>
        {local && (
          <>
            <MenuItem icon={<FolderOpen size={16} />} onSelect={() => openOnDesktop('folder', v.name)}>Open folder</MenuItem>
            <MenuItem icon={<Code2 size={16} />} onSelect={() => openOnDesktop('editor', v.name)}>Open in editor</MenuItem>
            <MenuItem icon={<SquareTerminal size={16} />} onSelect={() => openOnDesktop('terminal', v.name)}>Open terminal</MenuItem>
            <MenuItem icon={<FileText size={16} />} onSelect={() => openOnDesktop('logs', v.name)}>Open log file</MenuItem>
            <MenuSeparator />
          </>
        )}
        {!v.temporary && (
          <>
            <MenuItem icon={<Pencil size={16} />} onSelect={() => openDialog({ kind: 'server', mode: 'manual', edit: v.name })}>Edit</MenuItem>
            <MenuItem icon={<Power size={16} />} onSelect={() => setEnabled(v.name, !v.enabled)}>{v.enabled ? 'Disable' : 'Enable'}</MenuItem>
            <MenuSeparator />
          </>
        )}
        <MenuItem icon={<Eraser size={16} />} onSelect={() => setConfirm('clear')}>Clear daemon scrollback</MenuItem>
        <MenuItem icon={<Trash2 size={16} />} danger onSelect={() => setConfirm('remove')}>Remove</MenuItem>
      </Menu>
      {confirm === 'remove' && (
        <ConfirmDialog
          title={`Remove ${v.name}?`}
          message={v.temporary ? 'This temporary copy is stopped and removed. The worktree and the config file are not touched.' : 'The server is stopped and removed from the config file. Project files are not touched.'}
          confirmLabel="Remove"
          onConfirm={() => (v.temporary ? removeTemporary(v.name) : removeServer(v.name))}
          onClose={() => setConfirm(null)}
        />
      )}
      {confirm === 'clear' && (
        <ConfirmDialog
          title={`Clear the scrollback of ${v.name}?`}
          message="The daemon forgets the output it keeps for this server, in every window that shows it. The log file on disk is kept."
          confirmLabel="Clear"
          onConfirm={() => clearScrollback(v.name)}
          onClose={() => setConfirm(null)}
        />
      )}
    </>
  )
}
