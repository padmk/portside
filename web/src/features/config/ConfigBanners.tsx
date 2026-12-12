import { AlertTriangle, Info } from 'lucide-react'
import type { ConfigInfo } from '../../api/types'
import { openDialog } from '../../state/ui'

export function ConfigBanners({ config }: { config: ConfigInfo }) {
  return (
    <>
      {config.error && (
        <div className="banner banner--bad" role="alert">
          <AlertTriangle size={16} aria-hidden="true" />
          <div className="body">
            <strong>The config has an error.</strong> The daemon keeps running the last working version.
            <pre>{config.error}</pre>
          </div>
          <button type="button" className="btn" onClick={() => openDialog({ kind: 'config' })}>
            Edit config
          </button>
        </div>
      )}
      {config.warnings && config.warnings.length > 0 && (
        <div className="banner banner--warn banner--quiet" role="status">
          <Info size={16} aria-hidden="true" />
          <div className="body">
            {config.warnings.map((w) => (
              <p key={w}>{w}</p>
            ))}
          </div>
        </div>
      )}
    </>
  )
}
