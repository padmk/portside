import { ExternalLink } from 'lucide-react'
import type { TailnetProblem } from '../../api/types'
import { t } from '../../i18n'
import { CommandLine } from '../../ui/CommandLine'
import { CopyButton } from '../../ui/CopyButton'
import { isMac } from '../../ui/keys'

const DOWNLOAD = 'https://tailscale.com/download'

/** The request that has a coding agent set up both computers, to copy. */
export function AgentPrompt({ prompt }: { prompt?: string }) {
  if (!prompt) return null
  return (
    <>
      <p className="peers-detail">{t('remote.agentHint')}</p>
      <CopyButton text={prompt} label={t('agents.prompt')} className="btn" size={14}>
        {t('agents.prompt')}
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
          <p>{t('remote.tsMissing')}</p>
          <p className="peers-detail">{t('remote.tsMissingHint')}</p>
          <a className="btn btn--primary" href={DOWNLOAD} target="_blank" rel="noreferrer">
            <ExternalLink size={14} aria-hidden="true" />
            {t('remote.tsDownload')}
          </a>
          {isMac && (
            <>
              <p className="peers-detail">{t('remote.tsBrew')}</p>
              <CommandLine prompt={false} command="brew install --cask tailscale-app" />
            </>
          )}
        </>
      ) : problem === 'stopped' ? (
        <>
          <p>{t('remote.tsStopped')}</p>
          <p className="peers-detail">{isMac ? t('remote.tsStoppedMac') : t('remote.tsStoppedOther')}</p>
          {!isMac && <CommandLine prompt={false} command="sudo tailscale up" />}
        </>
      ) : problem === 'signedOut' ? (
        <>
          <p>{t('remote.tsSignedOut')}</p>
          <p className="peers-detail">{t('remote.tsSignedOutHint')}</p>
          {!isMac && <CommandLine prompt={false} command="sudo tailscale up" />}
        </>
      ) : (
        <>
          <p>{t('remote.noTailnet')}</p>
          {detail && <p className="peers-detail mono">{detail}</p>}
        </>
      )}
      <AgentPrompt prompt={prompt} />
    </div>
  )
}
