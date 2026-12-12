import { closeDialog } from '../../state/ui'
import { Dialog } from '../../ui/Dialog'
import { SHORTCUTS } from '../../app/shortcuts'
import { keyLabel } from '../../ui/keys'
import './settings.css'


export function ShortcutsDialog() {
  return (
    <Dialog title="Keyboard shortcuts" size="md" onClose={closeDialog}>
      <div className="shortcuts">
        {SHORTCUTS.map((g) => (
          <section key={g.title}>
            <h3>{g.title}</h3>
            <dl>
              {g.items.map((item) => (
                <div key={item.keys.join(' ')} className="shortcut">
                  <dt>
                    {item.keys.map((k, i) => (
                      <span key={k}>
                        {i > 0 && <span className="then">{item.chord ? 'then' : '+'}</span>}
                        <kbd>{keyLabel(k)}</kbd>
                      </span>
                    ))}
                  </dt>
                  <dd>{item.label}</dd>
                </div>
              ))}
            </dl>
          </section>
        ))}
      </div>
    </Dialog>
  )
}
