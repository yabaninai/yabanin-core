import { useCallback, useEffect, useId, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { getRequestAttempts, type RequestAttemptPage, type RequestAttemptSelection } from '../../api/requests'
import { ApiError } from '../../api/transport'
import { appendAttemptPage, attemptCoverageState, attemptRowKey, attemptWaterfall, type AttemptTiming } from '../../lib/attemptWaterfall'
import { StateNotice } from './StateNotice'

export interface RequestAttemptsScope {
  orgId: string
  requestId: string
  rowKeys: readonly string[]
}

export function RequestAttempts({ scope }: { scope?: RequestAttemptsScope }) {
  const { t } = useTranslation()
  const heading = useId()
  if (!scope) return null
  const { orgId, requestId, rowKeys } = scope
  const rowKey = attemptRowKey(rowKeys)
  // Remount the paginator on any selection change so its rows and cursor cannot carry over.
  return (
    <section aria-labelledby={heading} className="flex min-w-0 flex-col gap-2 border-t border-[color:var(--astra-rule)] pt-3">
      <h4 id={heading} className="text-sm font-semibold text-[color:var(--astra-ink)]">{t('attempts.heading')}</h4>
      {rowKey
        ? <AttemptPages key={JSON.stringify([orgId, requestId, rowKey])} orgId={orgId} requestId={requestId} rowKey={rowKey} />
        : <StateNotice state="warning" message={t('attempts.selectRow')} />}
    </section>
  )
}

type ReadFailure = 'forbidden' | 'unavailable' | 'failed'

function attemptReadFailure(error: unknown): ReadFailure {
  if (!(error instanceof ApiError)) return 'failed'
  if (error.status === 401 || error.status === 403) return 'forbidden'
  if (error.status === 404) return 'unavailable'
  return 'failed'
}

function useAttemptPages({ orgId, requestId, rowKey }: RequestAttemptSelection) {
  const [page, setPage] = useState<RequestAttemptPage | null>(null)
  const [pending, setPending] = useState(true)
  const [failure, setFailure] = useState<ReadFailure | null>(null)
  const inFlight = useRef<AbortController | null>(null)

  const load = useCallback(async (current?: RequestAttemptPage) => {
    if (inFlight.current) return
    const controller = new AbortController()
    inFlight.current = controller
    setPending(true)
    setFailure(null)
    try {
      const next = await getRequestAttempts({ orgId, requestId, rowKey }, {
        signal: controller.signal, cursor: current?.next_cursor,
      })
      if (controller.signal.aborted) return
      setPage(current ? appendAttemptPage(current, next) : next)
    } catch (error) {
      if (controller.signal.aborted) return
      const reason = attemptReadFailure(error)
      if (reason !== 'failed') setPage(null)
      setFailure(reason)
    } finally {
      if (inFlight.current === controller) {
        inFlight.current = null
        setPending(false)
      }
    }
  }, [orgId, requestId, rowKey])

  useEffect(() => {
    void load()
    return () => {
      inFlight.current?.abort()
      inFlight.current = null
    }
  }, [load])

  return { page, pending, failure, load }
}

function AttemptPages(selection: RequestAttemptSelection) {
  const { page, pending, failure, load } = useAttemptPages(selection)
  // Keep the activated button mounted through loading and the last page so it retains focus.
  const [usedAction, setUsedAction] = useState(false)
  const cursor = page?.next_cursor
  const actionable = !!cursor || failure === 'failed'
  return (
    <>
      {page && <AttemptPageContent page={page} />}
      <AttemptReadNotice pending={pending} failure={failure} hasRows={!!page} />
      {(actionable || usedAction) && (
        <button type="button" aria-disabled={pending || !actionable}
          className="btn-secondary w-fit aria-disabled:cursor-default aria-disabled:text-[color:var(--astra-text-muted)]"
          onClick={() => {
            if (pending || !actionable) return
            setUsedAction(true)
            void load(page ?? undefined)
          }}>
          <AttemptActionLabel pending={pending} failure={failure} hasCursor={!!cursor} />
        </button>
      )}
      <AttemptPageStatus page={page} announce={usedAction && !pending && !failure} />
    </>
  )
}

function AttemptActionLabel({ pending, failure, hasCursor }: { pending: boolean; failure: ReadFailure | null; hasCursor: boolean }) {
  const { t } = useTranslation()
  if (pending) return t('attempts.loading')
  if (failure === 'failed') return t('common.retry')
  if (failure) return t('attempts.unavailableAction')
  if (hasCursor) return t('attempts.loadMore')
  return t('attempts.noMorePages')
}

function AttemptPageStatus({ page, announce }: { page: RequestAttemptPage | null; announce: boolean }) {
  const { t } = useTranslation()
  const count = page?.attempts?.length
  return <span role="status" className="sr-only">{announce && count ? t('attempts.loadedRows', { count }) : null}</span>
}

function AttemptReadNotice({ pending, failure, hasRows }: { pending: boolean; failure: ReadFailure | null; hasRows: boolean }) {
  const { t } = useTranslation()
  if (pending) return <p role="status" className="text-sm text-[color:var(--astra-text-muted)]">{t('attempts.loading')}</p>
  if (failure === 'forbidden') return <StateNotice state="error" message={t('attempts.forbidden')} />
  if (failure === 'unavailable') return <StateNotice state="error" message={t('attempts.unavailable')} />
  if (failure === 'failed') return <StateNotice state="error" message={hasRows ? t('attempts.pageFailed') : t('attempts.failed')} />
  return null
}

function AttemptPageContent({ page }: { page: RequestAttemptPage }) {
  const { t } = useTranslation()
  const state = attemptCoverageState(page)
  if (state === 'unknown') return <StateNotice state="warning" message={t('attempts.unknown')} />
  if (state === 'zero') return <StateNotice state="empty" message={t('attempts.zero')} />
  const { rows, endMs } = attemptWaterfall(page.attempts ?? [])
  return (
    <>
      {state === 'partial' && <StateNotice state="partial" message={t('attempts.partial')} />}
      {endMs > 0 && <Waterfall rows={rows} endMs={endMs} />}
      {rows.length > 0 && endMs === 0 && <StateNotice state="warning" message={t('attempts.noTiming')} />}
      {rows.length > 0 && <AttemptTable rows={rows} />}
    </>
  )
}

function AttemptTable({ rows }: { rows: AttemptTiming[] }) {
  const { t } = useTranslation()
  const caption = useId()
  return (
    <div role="region" aria-labelledby={caption} tabIndex={0} className="max-h-72 overflow-auto focus-visible:outline focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[color:var(--astra-focus)]">
      <table className="w-full text-start text-xs text-[color:var(--astra-ink)]">
        <caption id={caption} className="sr-only">{t('attempts.table')}</caption>
        <thead className="sticky top-0 bg-[color:var(--astra-surface-muted)]">
          <tr>
            {[t('attempts.ordinal'), t('attempts.target'), t('attempts.outcome'), t('attempts.timing'), t('attempts.noSend')]
              .map(label => <th key={label} scope="col" className="px-2 py-2 text-start">{label}</th>)}
          </tr>
        </thead>
        <tbody>{rows.map(row => <AttemptTableRow key={row.attempt.ordinal} row={row} />)}</tbody>
      </table>
    </div>
  )
}

function AttemptTableRow({ row }: { row: AttemptTiming }) {
  const { t } = useTranslation()
  const { attempt } = row
  return (
    <tr className="border-b border-[color:var(--astra-rule)] align-top">
      <th scope="row" className="px-2 py-2 text-start tabular-nums">{attempt.ordinal}</th>
      <td className="px-2 py-2 [overflow-wrap:anywhere]">
        <div>{t('attempts.candidate', { value: attempt.candidate_id })}</div>
        <div>{t('attempts.provider', { value: attempt.provider })}</div>
        <div>{t('attempts.model', { value: attempt.model_requested })}</div>
      </td>
      <td className="px-2 py-2 [overflow-wrap:anywhere]">
        <AttemptOutcome outcome={attempt.outcome} />
        <div>{attempt.termination}</div>
        {attempt.http_status !== null && <div>{t('attempts.httpStatus', { status: attempt.http_status })}</div>}
        {attempt.error_class && <div>{attempt.error_class}</div>}
      </td>
      <td className="px-2 py-2 tabular-nums"><TimingText row={row} /></td>
      <td className="px-2 py-2">{attempt.no_send ? t('attempts.yes') : t('attempts.no')}</td>
    </tr>
  )
}

function AttemptOutcome({ outcome }: { outcome: AttemptTiming['attempt']['outcome'] }) {
  const { t } = useTranslation()
  const labels = {
    executed: ['●', t('attempts.executed')],
    not_executed: ['○', t('attempts.notExecuted')],
    unknown: ['?', t('attempts.unknownOutcome')],
  }
  const [glyph, label] = labels[outcome]
  return <div><span aria-hidden="true" className="me-1">{glyph}</span>{label}</div>
}

function TimingText({ row }: { row: AttemptTiming }) {
  const { t } = useTranslation()
  const ms = (value: number | null) => value === null ? t('common.notRecorded') : t('attempts.milliseconds', { value })
  return (
    <>
      <div>{t('attempts.start', { value: ms(row.startMs) })}</div>
      <div>{t('attempts.firstByte', { value: ms(row.firstByteMs) })}</div>
      <div>{t('attempts.end', { value: ms(row.endMs) })}</div>
      <div>{t('attempts.duration', { value: ms(row.durationMs) })}</div>
    </>
  )
}

function Waterfall({ rows, endMs }: { rows: AttemptTiming[]; endMs: number }) {
  const { t } = useTranslation()
  return (
    <figure aria-hidden="true" className="flex flex-col gap-1 pe-1 text-xs text-[color:var(--astra-ink)]" dir="ltr" data-testid="attempt-waterfall">
      <figcaption>{t('attempts.axis')}</figcaption>
      <div className="ms-10 flex justify-between gap-2 border-b border-[color:var(--astra-rule-strong)] pb-1 tabular-nums">
        <span>{t('attempts.milliseconds', { value: 0 })}</span>
        <span>{t('attempts.milliseconds', { value: endMs })}</span>
      </div>
      {rows.map(row => <WaterfallRow key={row.attempt.ordinal} row={row} axisEnd={endMs} />)}
      <p className="text-[color:var(--astra-text-muted)]">{t('attempts.markerLegend')}</p>
    </figure>
  )
}

function WaterfallRow({ row, axisEnd }: { row: AttemptTiming; axisEnd: number }) {
  const { t } = useTranslation()
  const { attempt, span, firstByteMs } = row
  return (
    <div className="flex min-h-5 items-center">
      <span className="w-10 shrink-0 tabular-nums">#{attempt.ordinal}</span>
      {span ? (
        <div className="relative h-3 flex-1 bg-[color:var(--astra-surface-muted)]">
          <span data-testid={`attempt-span-${attempt.ordinal}`} className="absolute inset-y-0 bg-[color:var(--astra-action)]"
            style={{ left: `${(span.start / axisEnd) * 100}%`, width: `${((span.end - span.start) / axisEnd) * 100}%` }} />
          {row.durationMs === 0 && <span className="absolute inset-y-0 border-l-2 border-[color:var(--astra-action)]" style={{ right: `${((axisEnd - span.start) / axisEnd) * 100}%` }} />}
          {firstByteMs !== null && <span className="absolute -top-1 h-2 w-2 -translate-x-1/2 rotate-45 border border-[color:var(--astra-ink)] bg-[color:var(--astra-surface)]" style={{ left: `${(firstByteMs / axisEnd) * 100}%` }} />}
        </div>
      ) : <span className="text-[color:var(--astra-text-muted)]">{t('attempts.timingNotCaptured')}</span>}
    </div>
  )
}
