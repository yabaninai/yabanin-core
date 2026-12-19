import { useLayoutEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { listPolicyDecisions, type PolicyDecision } from '../api/client'
import { createDecisionPreviewLoader, type DecisionPreviewState } from './decisionPreviewLoader'

type Loader = ReturnType<typeof createDecisionPreviewLoader<PolicyDecision>>

export function CorrelationDecisions({ org, requestId, decisionsLink, inScope }: {
  org: string; requestId: string; decisionsLink: string; inScope: () => boolean
}) {
  const { t } = useTranslation()
  const [state, setState] = useState<DecisionPreviewState<PolicyDecision>>({ status: 'loading' })
  const loader = useRef<Loader | null>(null)
  useLayoutEffect(() => {
    const current = createDecisionPreviewLoader(
      signal => org ? listPolicyDecisions(org, 1, { requestId }, undefined, { signal }).then(result => result.rows) : Promise.reject(),
      setState, inScope,
    )
    loader.current = current
    current.load()
    return () => { current.dispose(); loader.current = null }
  }, [org, requestId, inScope])

  return (
    <section aria-label={t('explorer.correlationDecisionsHeading')} className="flex flex-col gap-2" data-testid="inspector-policy-decisions">
      <h4 className="text-xs font-medium uppercase tracking-wide text-[color:var(--astra-text-muted)]">{t('explorer.correlationDecisionsHeading')}</h4>
      <p className="text-xs text-[color:var(--astra-text-muted)]">{t('explorer.correlationDecisionsScope')}</p>
      {state.status === 'loading' && <p data-testid="inspector-decisions-loading">{t('states.loading')}</p>}
      {state.status === 'failed' && <div data-testid="inspector-decisions-failed">
        <p>{t('explorer.decisionsLoadFailed')}</p>
        <button type="button" className="text-sm underline" onClick={() => loader.current?.load()}>{t('common.retry')}</button>
      </div>}
      {state.status === 'ready' && (state.rows.length ? <>
        <ul className="flex flex-col gap-2 text-sm">{state.rows.slice(0, 5).map(d => <DecisionRow key={d.id} decision={d} />)}</ul>
        {state.rows.length > 5 && <p className="text-xs">{t('explorer.decisionsMore')}</p>}
      </> : <p data-testid="inspector-decisions-empty">{t('explorer.decisionsEmpty')}</p>)}
      <a className="w-fit text-sm underline" href={decisionsLink} data-testid="inspector-decisions-open-log">{t('explorer.decisionsOpenLog')}</a>
    </section>
  )
}

function DecisionRow({ decision: d }: { decision: PolicyDecision }) {
  const { t } = useTranslation()
  return <li className="flex flex-col gap-1 rounded-[length:var(--astra-radius-control)] border border-[color:var(--astra-rule)] px-3 py-2" data-testid="inspector-decision-row">
    <div className="flex flex-wrap items-center gap-2">
      <span style={{ fontFamily: 'var(--astra-font-code)' }}>{d.policy_id}{d.policy_version > 0 ? ` @v${d.policy_version}` : ''}</span>
      <span>{d.mode}</span><span className="text-xs">{d.created_at}</span>
    </div>
    <p data-testid="inspector-decision-verdict">{d.mode === 'enforce'
      ? t('explorer.decisionActual', { verdict: d.verdict })
      : t('explorer.decisionShadow', { verdict: d.verdict })}</p>
    {!d.findings_valid && <p className="text-xs text-[color:var(--astra-warning)]">{t('explorer.decisionsFindingsInvalid')}</p>}
    {d.findings.length > 0 && <ul className="text-xs">{d.findings.map((f, i) => <li key={`${d.id}-${i}`}>{f.step ? `${f.step}: ${f.category}` : f.category}</li>)}</ul>}
  </li>
}
