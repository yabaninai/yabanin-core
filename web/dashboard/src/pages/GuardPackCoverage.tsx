import { useLayoutEffect, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { compareGuardPackCoverage, type GuardPackCoverage, type GuardPackScenario } from '../api/guardPacks.ts'
import { ApiError } from '../api/transport.ts'
import { StateNotice } from '../components/astra/StateNotice'
import { SigningIdentity } from './GuardPackIdentity'
import { GuardPackSampleComparison } from './GuardPackSampleComparison.tsx'
import { canCompare, comparisonRequest, confirmedChanges, type SignedReview } from './guardPacksModel.ts'

function SignedClaim({ state }: { state: GuardPackScenario['state'] }) {
  const { t } = useTranslation()
  const labels = {
    covered: t('guardPacks.coverage.covered'),
    partial: t('guardPacks.coverage.partial'),
    not_covered: t('guardPacks.coverage.notCovered'),
    unknown: t('guardPacks.coverage.unknown'),
  }
  const tones = {
    covered: 'text-[color:var(--astra-info)]',
    partial: 'text-[color:var(--astra-warning)]',
    not_covered: 'text-[color:var(--astra-danger)]',
    unknown: 'text-[color:var(--astra-text-muted)]',
  }
  return <span className={`font-medium ${tones[state]}`}>{labels[state]}</span>
}

export function SignedCoverage({ dir, coverage }: { dir: string; coverage: GuardPackCoverage }) {
  const { t } = useTranslation()
  return (
    <details className="mt-3 border-t border-[color:var(--astra-rule)]" data-testid={`guardpacks-coverage-${dir}`}>
      <summary className="cursor-pointer py-2 font-medium text-[color:var(--astra-action)] focus-visible:outline-[color:var(--astra-focus)]">
        {t('guardPacks.coverage.title')}
      </summary>
      <SigningIdentity source={coverage} />
      <table className="w-full table-fixed text-start text-sm">
        <caption className="py-3 text-start text-[color:var(--astra-text-muted)]">{t('guardPacks.coverage.scope')}</caption>
        <thead className="bg-[color:var(--astra-surface-muted)]">
          <tr>
            <th scope="col" className="w-32 px-3 py-2 text-start font-medium">{t('guardPacks.coverage.scenario')}</th>
            <th scope="col" className="w-52 px-3 py-2 text-start font-medium">{t('guardPacks.coverage.claim')}</th>
            <th scope="col" className="px-3 py-2 text-start font-medium">{t('guardPacks.coverage.reason')}</th>
          </tr>
        </thead>
        <tbody>
          {coverage.scenarios.map(row => (
            <tr key={row.ev_id} className="border-b border-[color:var(--astra-rule)] align-top">
              <th scope="row" className="px-3 py-2 text-start font-normal"><code dir="ltr">{row.ev_id}</code></th>
              <td className="px-3 py-2"><SignedClaim state={row.state} /></td>
              <td className="whitespace-pre-wrap px-3 py-2 [overflow-wrap:anywhere]"><bdi>{row.reason}</bdi></td>
            </tr>
          ))}
        </tbody>
      </table>
    </details>
  )
}

type Side = 'current' | 'previous'

function VersionChoice({ side, choices, value, onChange }: {
  side: Side; choices: SignedReview[]; value: string; onChange: (dir: string) => void
}) {
  const { t } = useTranslation()
  return (
    <label className="min-w-0 space-y-1 font-medium">
      <span>{side === 'current' ? t('guardPacks.compare.current') : t('guardPacks.statusPrevious')}</span>
      <select className="control font-normal" value={value} disabled={!choices.length}
        data-testid={`guardpacks-comparison-${side}`} onChange={e => onChange(e.target.value)}>
        <option value="">{t('guardPacks.compare.choose')}</option>
        {choices.map(review => (
          <option key={review.dir} value={review.dir} dir="ltr">{review.packId}@{review.version} · {review.signedCoverage.key_id}</option>
        ))}
      </select>
    </label>
  )
}

export type ComparisonFailure = 'denied' | 'stale' | 'unavailable'
type RejectComparison = (error: ComparisonFailure) => void

function failureReason(err: unknown): ComparisonFailure {
  if (!(err instanceof ApiError)) return 'unavailable'
  if (err.status === 401 || err.status === 403) return 'denied'
  return err.status === 409 ? 'stale' : 'unavailable'
}

export function CoverageComparison({ candidates, error, onFailure }: {
  candidates: SignedReview[]; error: ComparisonFailure | null; onFailure: RejectComparison
}) {
  const { t } = useTranslation()
  const [currentDir, setCurrentDir] = useState('')
  const [previousDir, setPreviousDir] = useState('')
  if (error) {
    return (
      <div data-testid="guardpacks-comparison-error" role="alert">
        <StateNotice state={error === 'stale' ? 'stale' : 'error'} message={t('guardPacks.compare.retry')}
          title={error === 'denied' ? t('guardPacks.compare.denied') : undefined} />
      </div>
    )
  }
  if (!candidates.length) return null
  const current = candidates.find(item => item.dir === currentDir)
  const alternatives = current ? candidates.filter(item => canCompare(current, item)) : []
  const previous = alternatives.find(item => item.dir === previousDir)
  return (
    <section data-testid="guardpacks-comparison" aria-labelledby="guardpacks-compare"
      className="astra-panel space-y-3 px-4 py-4 text-sm text-[color:var(--astra-ink)]">
      <h2 id="guardpacks-compare" className="text-base font-semibold">{t('guardPacks.compare.title')}</h2>
      <p className="max-w-3xl text-[color:var(--astra-text-muted)]">{t('guardPacks.compare.intro')}</p>
      <div className="grid grid-cols-2 gap-4">
        <VersionChoice side="current" choices={candidates} value={currentDir}
          onChange={dir => { setCurrentDir(dir); setPreviousDir('') }} />
        <VersionChoice side="previous" choices={alternatives} value={previousDir} onChange={setPreviousDir} />
      </div>
      <CompareAction key={JSON.stringify([currentDir, previousDir])}
        current={current} previous={previous} onFailure={onFailure}
        onDismiss={() => { setCurrentDir(''); setPreviousDir('') }} />
    </section>
  )
}

type Pair = { current: SignedReview; previous: SignedReview }

function CompareAction({ current, previous, onFailure, onDismiss }: Partial<Pair> & {
  onFailure: RejectComparison; onDismiss: () => void
}) {
  const { t } = useTranslation()
  const [changes, setChanges] = useState<string[] | null>(null)
  const [loading, setLoading] = useState(false)
  const request = useRef<AbortController | null>(null)
  useLayoutEffect(() => () => request.current?.abort(), [])
  const pair = current && previous ? { current, previous } : null

  async function submit() {
    if (!current || !previous || request.current) return
    const body = comparisonRequest(current, previous)
    if (!body) return
    const controller = new AbortController()
    request.current = controller
    setChanges(null)
    setLoading(true)
    try {
      const reply = await compareGuardPackCoverage(body, { signal: controller.signal, timeoutMs: 30_000 })
      if (controller.signal.aborted) return
      const ids = confirmedChanges(reply, current, previous)
      if (!ids) return onFailure('unavailable')
      setChanges(ids)
      setLoading(false)
      request.current = null
    } catch (err) {
      if (!controller.signal.aborted) onFailure(failureReason(err))
    }
  }

  return (
    <>
      <div className="flex items-center justify-between gap-3">
        <button type="button" className="btn-secondary" data-testid="guardpacks-comparison-submit"
          aria-busy={loading} disabled={!pair || loading} onClick={() => void submit()}>
          {loading ? t('common.loading') : t('guardPacks.compare.submit')}
        </button>
        {pair && <button type="button" className="btn-secondary" data-testid="guardpacks-comparison-dismiss" onClick={onDismiss}>
          {t('common.dismiss')}
        </button>}
      </div>
      {pair && changes && <ComparisonTable {...pair} changes={changes} />}
      {pair && <GuardPackSampleComparison {...pair} onError={err => onFailure(failureReason(err))} />}
    </>
  )
}

function VersionHeader({ label, review }: { label: string; review: SignedReview }) {
  return (
    <th scope="col" className="space-y-2 px-3 py-3 text-start align-top font-medium [overflow-wrap:anywhere]">
      <p>{label} · <bdi>{review.packId}@{review.version}</bdi></p>
      <SigningIdentity source={review.signedCoverage} />
    </th>
  )
}

function displayedReason(text: string) {
  return /[\r\n\t]/.test(text) ? JSON.stringify(text) : text
}

function ClaimCell({ claim }: { claim: GuardPackScenario }) {
  return (
    <td className="px-3 py-2 [overflow-wrap:anywhere]">
      <SignedClaim state={claim.state} />
      {claim.reason && <p className="mt-1 whitespace-pre-wrap"><bdi>{displayedReason(claim.reason)}</bdi></p>}
    </td>
  )
}

function ComparisonTable({ current, previous, changes }: Pair & { changes: string[] }) {
  const { t } = useTranslation()
  return (
    <div data-testid="guardpacks-comparison-result">
      <p role="status" className="font-medium">
        {changes.length ? t('guardPacks.compare.summary', { total: changes.length }) : t('guardPacks.compare.same')}
      </p>
      <table className="w-full table-fixed">
        <caption className="py-2 text-start text-[color:var(--astra-text-muted)]">{t('guardPacks.compare.scope')}</caption>
        <thead className="bg-[color:var(--astra-surface-muted)]">
          <tr>
            <th scope="col" className="w-44 px-3 py-3 text-start align-top font-medium">{t('guardPacks.coverage.scenario')}</th>
            <VersionHeader label={t('guardPacks.compare.current')} review={current} />
            <VersionHeader label={t('guardPacks.statusPrevious')} review={previous} />
          </tr>
        </thead>
        <tbody>
          {current.signedCoverage.scenarios.map((row, index) => {
            const before = previous.signedCoverage.scenarios[index]
            const changed = changes.includes(row.ev_id)
            return (
              <tr key={row.ev_id} data-testid={`guardpacks-comparison-${row.ev_id}`} data-changed={changed}
                className="border-b border-[color:var(--astra-rule)] align-top data-[changed=true]:bg-[color:var(--astra-info-surface)]">
                <th scope="row" className="px-3 py-2 text-start font-normal">
                  <code dir="ltr">{row.ev_id}</code>
                  {changed && <p className="mt-1 text-xs font-medium text-[color:var(--astra-info)]">
                    {row.state === before.state ? t('guardPacks.compare.reason') : t('guardPacks.compare.claim')}
                  </p>}
                </th>
                <ClaimCell claim={row} />
                <ClaimCell claim={before} />
              </tr>
            )
          })}
        </tbody>
      </table>
    </div>
  )
}
