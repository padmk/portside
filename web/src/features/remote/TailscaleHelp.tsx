import { ExternalLink } from 'lucide-react'
import type { TailnetProblem } from '../../api/types'
import { CommandLine } from '../../ui/CommandLine'
import { CopyButton } from '../../ui/CopyButton'
import { isMac } from '../../ui/keys'

const DOWNLOAD = 'https://tailscale.com/download'

/** The request that has a coding agent set up both computers, to copy. */
export function AgentPrompt({ prompt }: { prompt?: string }) {
  if (!prompt) return null
  return (
    <>
      <p className="peers-detail">Or let your coding agent set up both computers: Tailscale, sharing and pairing.</p>
      <CopyButton text={prompt} label="Copy prompt for your agent" className="btn" size={14}>
        Copy prompt for your agent
      </CopyButton>
    </>
  )
}

/** What to do when Tailscale, which connecting computers needs, is missing, off or signed out. */
export function TailscaleHelp({ problem, detail, prompt }: { problem?: TailnetProblem; detail?: string; prompt?: string }) {
  return (
    <div className="peers-empty" role="status">
      {problem === 'missing' ? (
        <>
          <p>Tailscale is not installed on this computer.</p>
          <p className="peers-detail">Computers connect over Tailscale. Install it on both and sign in with the same account.</p>
          <a className="btn btn--primary" href={DOWNLOAD} target="_blank" rel="noreferrer">
            <ExternalLink size={14} aria-hidden="true" />
            Download Tailscale
          </a>
          {isMac && (
            <>
              <p className="peers-detail">or with Homebrew:</p>
              <CommandLine prompt={false} command="brew install --cask tailscale-app" />
            </>
          )}
        </>
      ) : problem === 'stopped' ? (
        <>
          <p>Tailscale is not connected on this computer.</p>
          <p className="peers-detail">{isMac ? 'Open Tailscale in the menu bar and connect, then scan again.' : 'Connect it, then scan again:'}</p>
          {!isMac && <CommandLine prompt={false} command="sudo tailscale up" />}
        </>
      ) : problem === 'signedOut' ? (
        <>
          <p>Tailscale is waiting for you to sign in.</p>
          <p className="peers-detail">Sign in with the same account as your other computer. A new device may also need approval in the Tailscale admin console.</p>
          {!isMac && <CommandLine prompt={false} command="sudo tailscale up" />}
        </>
      ) : (
        <>
          <p>Tailscale is not running or not installed on this computer.</p>
          {detail && <p className="peers-detail mono">{detail}</p>}
        </>
      )}
      <AgentPrompt prompt={prompt} />
    </div>
  )
}
