import type { FormEvent, ReactNode } from 'react'
import { useTranslation } from 'react-i18next'
import { firstRequestLink } from '../../lib/onboarding'
import type { SetupRequestEntryState } from './useSetupRequestEvidence'

interface SetupRequestEvidenceProps {
  org: string
  evidenceRequest: string | null
  requestEntry: string
  setRequestEntry: (value: string) => void
  entryState: SetupRequestEntryState
  requestIdParam: string
  setRequestIdParam: (id: string) => void
  retryCheck: () => void
}

export function SetupRequestEvidence(props: SetupRequestEvidenceProps): ReactNode {
  const { t } = useTranslation()
  const draft = props.requestEntry.trim()
  // A late response belongs to the URL request, even if the input has moved on.
  const sameRequest = draft === props.requestIdParam.trim()
  const state = sameRequest ? props.entryState : 'idle'
  const linkRequest = sameRequest && draft === props.evidenceRequest ? draft : null
  const checking = state === 'checking'
  const submit = (e: FormEvent) => {
    e.preventDefault()
    if (!draft || checking) return
    if (sameRequest) props.retryCheck()
    else props.setRequestIdParam(draft)
  }
  return (
    <>
      <form className="flex flex-wrap items-center gap-2" onSubmit={submit}>
        <label htmlFor="welcome-setup-request-input" className="sr-only">
          {t('welcome.setupRequestIdLabel')}
        </label>
        <input
          id="welcome-setup-request-input"
          data-testid="welcome-setup-request-input"
          className="input min-h-[44px] max-w-[24rem] flex-1 font-mono text-xs"
          placeholder={t('welcome.setupRequestIdPlaceholder')}
          value={props.requestEntry}
          onChange={(e) => props.setRequestEntry(e.target.value)}
          autoComplete="off"
          spellCheck={false}
        />
        <button
          type="submit"
          className="btn-secondary min-h-[44px]"
          data-testid="welcome-setup-request-verify"
          aria-busy={checking}
          disabled={checking}
        >
          {t(checking ? 'welcome.stateChecking' : 'welcome.setupRequestIdVerify')}
        </button>
      </form>
      {state === 'invalid' && (
        <p className="text-sm" role="alert" data-testid="welcome-setup-request-invalid">
          {t('welcome.setupRequestNotFound')}
        </p>
      )}
      {state === 'unavailable' && (
        <p className="text-sm" role="alert" data-testid="welcome-setup-request-unavailable">
          {t('welcome.setupRequestUnavailable')}
        </p>
      )}
      {linkRequest && (
        <a href={firstRequestLink(props.org, linkRequest)} className="btn-secondary w-fit min-h-[44px]" data-testid="welcome-first-request-link">
          {t('welcome.viewFirstRequest')}
        </a>
      )}
    </>
  )
}
