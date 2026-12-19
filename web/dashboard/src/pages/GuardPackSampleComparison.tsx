import { useLayoutEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { compareGuardPackSample } from '../api/guardPacks.ts'
import { SigningIdentity } from './GuardPackIdentity'
import { comparisonRequest, type SignedReview } from './guardPacksModel.ts'
import {
  confirmedSampleComparison, firstMatchDifference, sampleBoundaries, type SampleComparison, type SampleSide,
} from './guardPackSampleComparison.ts'

const PAGE_SIZE = 50

type SampleProps = {
  current: SignedReview
  previous: SignedReview
  onError: (err?: unknown) => void
}

export function GuardPackSampleComparison({ current, previous, onError }: SampleProps) {
  const { t } = useTranslation()
  const input = useRef<HTMLTextAreaElement>(null)
  const request = useRef<AbortController | null>(null)
  const [draft, setDraft] = useState<'empty' | 'valid' | 'invalid'>('empty')
  const [loading, setLoading] = useState(false)
  const [result, setResult] = useState<SampleComparison | null>(null)
  useLayoutEffect(() => () => request.current?.abort(), [])

  function edit(text: string) {
    setResult(null)
    setDraft(!text ? 'empty' : sampleBoundaries(text) ? 'valid' : 'invalid')
  }

  async function submit() {
    const field = input.current
    if (!field || request.current) return
    const pins = comparisonRequest(current, previous)
    const boundaries = sampleBoundaries(field.value)
    if (!pins || !boundaries) return
    const controller = new AbortController()
    request.current = controller
    setLoading(true)
    try {
      const reply = compareGuardPackSample({ ...pins, sample: field.value }, { signal: controller.signal, timeoutMs: 30_000 })
      field.value = ''
      edit('')
      const value = await reply
      if (controller.signal.aborted) return
      const comparison = confirmedSampleComparison(value, pins, boundaries)
      if (!comparison) return onError()
      setResult(comparison)
      request.current = null
      setLoading(false)
    } catch (err) {
      if (!controller.signal.aborted) onError(err)
    }
  }

  return (
    <section className="space-y-3 border-t border-[color:var(--astra-rule)] pt-4"
      data-testid="guardpacks-sample-compare" aria-labelledby="guardpacks-sample-compare-heading">
      <h3 className="font-semibold" id="guardpacks-sample-compare-heading">{t('guardPacks.sampleCompare.title')}</h3>
      <p id="guardpacks-sample-guide" className="max-w-3xl text-[color:var(--astra-text-muted)]">{t('guardPacks.sampleCompare.intro')}</p>
      <label className="block space-y-1">
        <span className="font-medium">{t('guardPacks.sampleCompare.field')}</span>
        <textarea ref={input} className="control font-[family-name:var(--astra-font-code)]" rows={3} dir="auto"
          autoComplete="off" autoCapitalize="off" autoCorrect="off" spellCheck={false}
          data-testid="guardpacks-sample-compare-input" aria-describedby="guardpacks-sample-guide"
          aria-invalid={draft === 'invalid'} onChange={e => edit(e.target.value)} disabled={loading} />
      </label>
      {draft === 'invalid' && <p role="alert" data-testid="guardpacks-sample-compare-invalid"
        className="text-[color:var(--astra-danger)]">{t('guardPacks.sampleCompare.invalid')}</p>}
      <button type="button" className="btn-secondary" data-testid="guardpacks-sample-compare-submit"
        disabled={draft !== 'valid' || loading} aria-busy={loading} onClick={() => void submit()}>
        {loading ? t('common.loading') : t('guardPacks.sampleCompare.submit')}
      </button>
      {result && <SampleResult result={result} />}
    </section>
  )
}

type Side = 'current' | 'previous'

const differenceIds = {
  current: 'guardpacks-sample-compare-difference-current',
  previous: 'guardpacks-sample-compare-difference-previous',
}

function differencePage(index: number, total: number) {
  const row = Math.min(index, Math.max(0, total - 1))
  return Math.floor(row / PAGE_SIZE) * PAGE_SIZE
}

function SampleResult({ result }: { result: SampleComparison }) {
  const { t } = useTranslation()
  const [offsets, setOffsets] = useState({ current: 0, previous: 0 })
  const pendingFocus = useRef<Side | null>(null)
  const difference = useMemo(() => firstMatchDifference(result.current.matches, result.previous.matches), [result])

  function jump(side: Side) {
    pendingFocus.current = side
    setOffsets({
      current: differencePage(difference, result.current.matches.length),
      previous: differencePage(difference, result.previous.matches.length),
    })
  }

  useLayoutEffect(() => {
    const side = pendingFocus.current
    if (!side) return
    pendingFocus.current = null
    const other = side === 'current' ? 'previous' : 'current'
    const target = document.getElementById(differenceIds[side])
    document.getElementById(differenceIds[other])?.scrollIntoView({ block: 'center' })
    target?.focus({ preventScroll: true })
    target?.scrollIntoView({ block: 'center' })
  }, [offsets])

  return (
    <div className="space-y-3" data-testid="guardpacks-sample-compare-result">
      <p role="status" className="font-semibold">
        {result.matches_changed ? t('guardPacks.sampleCompare.changed') : t('guardPacks.sampleCompare.same')}{' '}
        {difference >= 0 && <span>{t('guardPacks.sampleCompare.firstDifference', { position: difference + 1 })}</span>}
      </p>
      {difference >= 0 && (
        <div className="flex flex-wrap gap-2">
          <button type="button" className="btn-secondary whitespace-normal" data-testid="guardpacks-sample-compare-jump-current"
            onClick={() => jump('current')}>{t('guardPacks.sampleCompare.jumpCurrent')}</button>
          <button type="button" className="btn-secondary whitespace-normal" data-testid="guardpacks-sample-compare-jump-previous"
            onClick={() => jump('previous')}>{t('guardPacks.sampleCompare.jumpPrevious')}</button>
        </div>
      )}
      {result.comparison_at_limit && (
        <p className="bg-[color:var(--astra-warning-surface)] px-3 py-2 text-[color:var(--astra-warning)]"
          data-testid="guardpacks-sample-compare-limit">{t('guardPacks.sampleCompare.limit')}</p>
      )}
      <div className="grid grid-cols-2 items-start gap-4">
        <MatchTable side="current" label={t('guardPacks.compare.current')} source={result.current} difference={difference}
          offset={offsets.current} setOffset={current => setOffsets(prev => ({ ...prev, current }))} />
        <MatchTable side="previous" label={t('guardPacks.statusPrevious')} source={result.previous} difference={difference}
          offset={offsets.previous} setOffset={previous => setOffsets(prev => ({ ...prev, previous }))} />
      </div>
    </div>
  )
}

type MatchTableProps = {
  side: Side
  label: string
  source: SampleSide
  difference: number
  offset: number
  setOffset: (offset: number) => void
}

const highlight = 'bg-[color:var(--astra-accent-surface)] focus:outline focus:outline-[3px] focus:outline-[color:var(--astra-focus)] focus:outline-offset-[-3px]'

function MatchTable({ side, label, source, difference, offset, setOffset }: MatchTableProps) {
  const { t } = useTranslation()
  const total = source.matches.length
  const id = `guardpacks-sample-compare-${side}`
  const targetId = differenceIds[side]
  const target = { id: targetId, 'data-testid': targetId, 'aria-describedby': id, tabIndex: -1 }
  const missing = difference === total && offset + PAGE_SIZE >= total
  return (
    <section className="min-w-0 space-y-2" aria-labelledby={id} data-testid={id}>
      <h4 id={id} className="font-medium [overflow-wrap:anywhere]">
        {label} · <bdi>{source.pack_id}@{source.pack_version}</bdi>
      </h4>
      <SigningIdentity source={source} />
      <p className="font-medium">
        {t('guardPacks.sampleCompare.total', { total })}
        {source.at_finding_limit && <span className="ms-2 text-[color:var(--astra-warning)]">{t('guardPacks.sampleCompare.capped')}</span>}
      </p>
      {total > PAGE_SIZE && (
        <div role="group" aria-labelledby={id} className="flex flex-wrap items-center gap-2 text-xs">
          <span aria-live="polite">{t('pagination.range', { from: offset + 1, to: Math.min(total, offset + PAGE_SIZE), total })}</span>
          <button type="button" className="btn-secondary" data-testid={`${id}-prev`} disabled={offset === 0}
            onClick={() => setOffset(offset - PAGE_SIZE)}>{t('common.prev')}</button>
          <button type="button" className="btn-secondary" data-testid={`${id}-next`} disabled={offset + PAGE_SIZE >= total}
            onClick={() => setOffset(offset + PAGE_SIZE)}>{t('common.next')}</button>
        </div>
      )}
      <div key={offset} className="max-h-72 scroll-pt-12 overflow-auto focus-visible:outline focus-visible:outline-[color:var(--astra-focus)]"
        role="group" aria-labelledby={id} tabIndex={total > 0 ? 0 : undefined}>
        {total > 0 && (
          <table aria-labelledby={id} className="w-full table-fixed text-start text-xs">
            <thead className="sticky top-0 z-10 bg-[color:var(--astra-surface-muted)]">
              <tr>
                <th scope="col" className="px-2 py-2 text-start">{t('guardPacks.sampleCompare.rule')}</th>
                <th scope="col" className="px-2 py-2 text-start">{t('guardPacks.colVersion')}</th>
                <th scope="col" className="px-2 py-2 text-start">{t('guardPacks.findingOffsets')}</th>
              </tr>
            </thead>
            <tbody>
              {source.matches.slice(offset, offset + PAGE_SIZE).map((match, index) => {
                const here = offset + index === difference
                return (
                  <tr key={offset + index} {...(here ? target : {})}
                    className={`border-b border-[color:var(--astra-rule)] align-top ${here ? highlight : ''}`}>
                    <td className="break-all px-2 py-2"><code dir="ltr">{match.rule_id}</code></td>
                    <td className="break-all px-2 py-2"><code dir="ltr">{match.rule_version}</code></td>
                    <td className="px-2 py-2"><code dir="ltr">[{match.start_byte}, {match.end_byte})</code></td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        )}
        {missing && <p {...target} className={`px-2 py-2 ${highlight}`}>{t('guardPacks.sampleCompare.missing')}</p>}
      </div>
    </section>
  )
}
