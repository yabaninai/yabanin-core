import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode, type RefObject } from 'react'
import { useTranslation } from 'react-i18next'
import { PageHeader } from '../components/astra/PageHeader'
import { StateNotice, type StateNoticeProps } from '../components/astra/StateNotice'
import { DataTable, type DataTableColumn } from '../components/astra/DataTable'
import {
  activateGuardPack, guardPackStatus, listGuardPacks, rollbackGuardPack,
  simulateGuardPack, validateGuardPack,
  type GuardPackCoverage, type GuardPackList, type GuardPackRow, type GuardPackSimulation,
} from '../api/guardPacks.ts'
import { listAuditLogs, type AuditLogEntry } from '../api/audit.ts'
import { ApiError } from '../api/transport.ts'
import {
  activePackDir, createGuardPackReview, durableVersionLabel, filterGuardPackJournal, findingSelections, guardPackErrorView,
  isManifestSha256, matchesSimulation, packRows, reviewablePackRow, reviewForRow, simulationInvalidatesReview, statusView,
  type GuardPackErrorView, type GuardPackReview, type GuardPackStatusView,
} from './guardPacksModel.ts'

type MutationOutcome =
  | { kind: 'activated'; activeVersion: string; previousVersion: string }
  | { kind: 'rolledBack'; activeVersion: string; previousVersion: string }
  | { kind: 'error'; view: GuardPackErrorView }

type ValidationEntry =
  | { kind: 'pending'; packId: string; version: string }
  | { kind: 'success'; review: GuardPackReview; detectors: number }
  | { kind: 'error'; message?: string }

function hasPendingValidation(entries: ReadonlyMap<string, ValidationEntry>): boolean {
  return Array.from(entries.values()).some(entry => entry.kind === 'pending')
}

function accessDenied(err: unknown): boolean {
  return err instanceof ApiError && (err.status === 401 || err.status === 403)
}

function usePackValidation() {
  const [validation, setValidation] = useState<ReadonlyMap<string, ValidationEntry>>(() => new Map())
  const latest = useRef(validation)

  useEffect(() => () => { latest.current = new Map() }, [])

  const publish = useCallback((next: Map<string, ValidationEntry>) => {
    latest.current = next
    setValidation(next)
  }, [])

  const clearValidation = useCallback(() => publish(new Map()), [publish])

  function setEntry(dir: string, entry: ValidationEntry) {
    const next = new Map(latest.current)
    next.set(dir, entry)
    publish(next)
  }

  function invalidateFromSimulation(packId: string, version: string, result: GuardPackSimulation | null, error?: unknown) {
    if (accessDenied(error)) return clearValidation()
    const next = new Map(latest.current)
    for (const [dir, entry] of next) {
      if (entry.kind !== 'success') continue
      if (simulationInvalidatesReview(entry.review, packId, version, result?.manifest_sha256, result?.digest)) next.delete(dir)
    }
    if (next.size !== latest.current.size) publish(next)
  }

  async function validate(row: GuardPackRow & { pack_id: string; pack_version: string }) {
    const { dir } = row
    if (latest.current.get(dir)?.kind === 'pending') return
    const pending = { kind: 'pending', packId: row.pack_id, version: row.pack_version } as const
    setEntry(dir, pending)
    let entry: ValidationEntry
    try {
      const result = await validateGuardPack(pending.packId, pending.version)
      const review = createGuardPackReview(row, result)
      entry = review && Number.isSafeInteger(result.detectors) && result.detectors >= 0
        ? { kind: 'success', review, detectors: result.detectors } : { kind: 'error' }
    } catch (err) {
      if (latest.current.get(dir) !== pending) return
      entry = { kind: 'error', message: requestErrorMessage(err) }
      if (accessDenied(err)) return publish(new Map([[dir, entry]]))
    }
    // An invalidated or replaced request cannot publish a verdict.
    if (latest.current.get(dir) === pending) setEntry(dir, entry)
  }

  return {
    validation, validate, clearValidation, invalidateFromSimulation,
    hasPending: () => hasPendingValidation(latest.current),
    currentReview: (row: GuardPackRow) => entryReview(row, latest.current.get(row.dir)),
  }
}

function entryReview(row: GuardPackRow, entry: ValidationEntry | undefined): GuardPackReview | null {
  return entry?.kind === 'success' ? reviewForRow(row, entry.review) : null
}

function requestErrorMessage(err: unknown): string {
  return err instanceof ApiError ? err.message : String(err)
}

function simulationErrorMessage(t: TFunc, err: unknown): string {
  // An API or JSON parse error may contain part of the submitted sample.
  if (!(err instanceof ApiError)) return t('rules.previewUnavailable')
  if (err.status === 404) return t('guardPacks.errorKind.notFound')
  if (err.status === 503) return t('guardPacks.errorKind.unwired')
  return `HTTP ${err.status} · ${t('rules.previewUnavailable')}`
}

function usePackInventory(clearValidation: () => void) {
  const [list, setList] = useState<GuardPackList | null>(null)
  const [status, setStatus] = useState<GuardPackStatusView | null>(null)
  const [listError, setListError] = useState('')
  const [statusError, setStatusError] = useState('')
  const [loading, setLoading] = useState(true)
  const genRef = useRef(0)

  const refresh = useCallback(async () => {
    const gen = ++genRef.current
    clearValidation()
    setLoading(true)
    const [nextList, nextStatus] = await Promise.allSettled([listGuardPacks(), guardPackStatus()])
    if (gen !== genRef.current) return
    setList(nextList.status === 'fulfilled' ? nextList.value : null)
    setListError(nextList.status === 'rejected' ? requestErrorMessage(nextList.reason) : '')
    setStatus(nextStatus.status === 'fulfilled' ? statusView(nextStatus.value) : null)
    setStatusError(nextStatus.status === 'rejected' ? requestErrorMessage(nextStatus.reason) : '')
    setLoading(false)
  }, [clearValidation])

  useEffect(() => { void refresh() }, [refresh])
  return { list, status, listError, statusError, loading, refresh }
}

export function GuardPacksPage() {
  const { t } = useTranslation()
  const { validation, validate, clearValidation, invalidateFromSimulation, hasPending, currentReview } = usePackValidation()
  const { list, status, listError, statusError, loading, refresh } = usePackInventory(clearValidation)

  const [sample, setSample] = useState('')
  const [simulation, setSimulation] = useState<GuardPackSimulation | null>(null)
  const [simulateError, setSimulateError] = useState('')
  const [simulating, setSimulating] = useState(false)
  const simulationRequest = useRef<AbortController | null>(null)
  const sampleGeneration = useRef(0)
  const resetSimulation = () => {
    sampleGeneration.current++
    setSimulation(null)
    setSimulateError('')
  }

  const endSimulation = (request: AbortController | null) => {
    if (simulationRequest.current !== request) return
    simulationRequest.current = null
    setSimulating(false)
  }

  const [outcome, setOutcome] = useState<MutationOutcome | null>(null)
  const [writing, setWriting] = useState(false)
  const writingRef = useRef(false)

  const rows = packRows(list?.packs)
  const revision = status?.revision ?? null
  const busy = writing || simulating || loading
  const writesBlocked = busy || revision === null
  const validating = hasPendingValidation(validation)

  const retry = writing || loading ? undefined : {
    label: t('common.retry'),
    onClick: () => {
      simulationRequest.current?.abort()
      endSimulation(simulationRequest.current)
      resetSimulation()
      if (outcome?.kind === 'error' && outcome.view.kind === 'conflictState') {
        setOutcome({ kind: 'error', view: { kind: 'conflict', serverMessage: outcome.view.serverMessage } })
      }
      void refresh()
    },
  }

  const requestBusy = () => writingRef.current || simulationRequest.current !== null || loading

  const runValidate = (row: GuardPackRow) => {
    if (requestBusy() || !reviewablePackRow(row)) return
    setOutcome(null)
    void validate(row)
  }

  const beginWrite = () => {
    if (requestBusy()) return false
    writingRef.current = true
    setWriting(true)
    resetSimulation()
    clearValidation()
    setOutcome(null)
    return true
  }

  const endWrite = () => {
    writingRef.current = false
    setWriting(false)
  }

  const handleWriteError = async (err: unknown) => {
    const view = guardPackErrorView(err)
    setOutcome({ kind: 'error', view })
    if (view.kind === 'notFound' || view.kind === 'conflict' || view.kind === 'conflictState') await refresh()
  }

  const runActivate = async (row: GuardPackRow) => {
    const review = entryReview(row, validation.get(row.dir))
    if (revision === null || !review || review !== currentReview(row) || !beginWrite()) return
    try {
      const result = await activateGuardPack(review.packId, review.version, undefined, review.manifestSha256, revision)
      setOutcome({ kind: 'activated', activeVersion: result.active_version, previousVersion: result.previous_version })
      await refresh()
    } catch (err) {
      await handleWriteError(err)
    } finally {
      endWrite()
    }
  }

  const runRollback = async () => {
    if (revision === null || !beginWrite()) return
    try {
      const result = await rollbackGuardPack(undefined, revision)
      setOutcome({ kind: 'rolledBack', activeVersion: result.active_version, previousVersion: result.previous_version })
      await refresh()
    } catch (err) {
      await handleWriteError(err)
    } finally {
      endWrite()
    }
  }

  const runSimulate = async (row: GuardPackRow) => {
    if (requestBusy() || hasPending() || !reviewablePackRow(row)) return
    const request = new AbortController()
    simulationRequest.current = request
    setSimulating(true)
    resetSimulation()
    const generation = sampleGeneration.current
    const { pack_id: packId, pack_version: version } = row
    try {
      const result = await simulateGuardPack(packId, version, sample, { signal: request.signal })
      request.signal.throwIfAborted()
      if (!matchesSimulation(result, packId, version)) throw new Error(t('guardPacks.errorKind.http'))
      invalidateFromSimulation(packId, version, result)
      if (sampleGeneration.current === generation) setSimulation(result)
    } catch (err) {
      if (request.signal.aborted) return
      invalidateFromSimulation(packId, version, null, err)
      if (sampleGeneration.current === generation) setSimulateError(simulationErrorMessage(t, err))
    } finally {
      endSimulation(request)
    }
  }

  const [selectedDir, setSelectedDir] = useState('')
  const healthy = rows.filter(reviewablePackRow)
  const selectedRow = healthy.find(row => row.dir === selectedDir) ?? healthy[0] ?? null

  return (
    <div className="space-y-6">
      <PageHeader title={t('guardPacks.title')} purpose={t('guardPacks.purpose')} />

      <p className="max-w-3xl text-sm text-[color:var(--astra-text-muted)]">{t('guardPacks.intro')}</p>

      <PackStatus t={t} status={status} loading={loading} loadError={statusError} retry={retry} />
      <PackInventory t={t} rows={rows} activeVersion={status?.activeVersion ?? ''}
        loading={loading} loadError={listError} retry={retry} validation={validation}
        writing={writing} busy={busy} writesBlocked={writesBlocked}
        onValidate={runValidate} onActivate={runActivate} onSelect={row => { resetSimulation(); setSelectedDir(row.dir) }} />
      <PackSimulation t={t} row={selectedRow} sample={sample} onSampleChange={text => { resetSimulation(); setSample(text) }}
        simulation={simulation} error={simulateError} disabled={busy || validating} onSimulate={runSimulate} />
      <PackMutations t={t} outcome={outcome} disabled={writesBlocked} onRollback={runRollback} />
      <PackJournal t={t} outcome={outcome} />
    </div>
  )
}

function PackStatus({ t, status, loading, loadError, retry }: {
  t: TFunc; status: GuardPackStatusView | null; loading: boolean; loadError: string; retry: StateNoticeProps['action']
}) {
  return (
      <section aria-labelledby="guardpacks-status" data-testid="guardpacks-status" className="space-y-2">
        <h2 id="guardpacks-status" className="text-base font-semibold text-[color:var(--astra-ink)]">
          {t('guardPacks.statusTitle')}
        </h2>
        {loading && <StateNotice state="loading" message={t('table.fetchingScope')} />}
        {!loading && loadError && <StateNotice state="error" title={t('guardPacks.revisionUnavailable')} message={loadError} action={retry} />}
        {!loading && !loadError && status && <PackStatusValues t={t} status={status} retry={retry} />}
      </section>
  )
}

function PackStatusValues({ t, status, retry }: {
  t: TFunc; status: GuardPackStatusView; retry: StateNoticeProps['action']
}) {
  return (
    <div className="astra-panel grid gap-3 px-4 py-3 text-sm sm:grid-cols-2 lg:grid-cols-4" data-testid="guardpacks-status-values">
      <StatusCell label={t('guardPacks.statusActive')} value={status.activeVersion} testId="guardpacks-status-active">
        {status.activeManifestSha256 && <ManifestHash value={status.activeManifestSha256} testId="guardpacks-status-active-sha256" />}
        {status.activeUnpinned && <p className="mt-1 text-xs text-[color:var(--astra-text-muted)]">{t('guardPacks.statusUnpinned')}</p>}
      </StatusCell>
      <StatusCell label={t('guardPacks.statusPrevious')} value={status.previousVersion} testId="guardpacks-status-previous">
        {status.previousManifestSha256 && <ManifestHash value={status.previousManifestSha256} testId="guardpacks-status-previous-sha256" />}
      </StatusCell>
      <StatusCell label={t('guardPacks.statusStaged')} value={status.stagedVersion === '' ? '—' : status.stagedVersion} testId="guardpacks-status-staged" />
      <div className="min-w-0">
        <p className="text-[12px] uppercase tracking-wide text-[color:var(--astra-text-muted)]">{t('guardPacks.statusLoadCheck')}</p>
        {status.activePackLoadable ? (
          <p className="font-medium text-[color:var(--astra-ink)]" data-testid="guardpacks-status-loadable">{t('guardPacks.statusLoadOk')}</p>
        ) : (
          <p className="font-medium text-[color:var(--astra-ink)]" data-testid="guardpacks-status-load-error" title={status.loadError ?? ''}>
            {t('guardPacks.statusLoadFailed')}
          </p>
        )}
      </div>
      {status.revision !== null ? (
        <p className="text-[12px] font-medium text-[color:var(--astra-ink)] sm:col-span-2 lg:col-span-4" data-testid="guardpacks-status-revision">
          {t('guardPacks.statusRevision', { revision: status.revision })}
        </p>
      ) : (
        <div className="sm:col-span-2 lg:col-span-4">
          <StateNotice state="warning" message={t('guardPacks.revisionUnavailable')} action={retry} />
        </div>
      )}
      <p className="text-[12px] text-[color:var(--astra-text-muted)] sm:col-span-2 lg:col-span-4">{status.check}</p>
      {!status.activePackLoadable && status.loadError && (
        <p className="text-[12px] text-[color:var(--astra-ink)] sm:col-span-2 lg:col-span-4" data-testid="guardpacks-status-load-error-detail">{status.loadError}</p>
      )}
    </div>
  )
}

function PackInventory({ t, rows, activeVersion, loading, loadError, retry, validation, writing, busy, writesBlocked, onValidate, onActivate, onSelect }: {
  t: TFunc; rows: GuardPackRow[]; activeVersion: string; loading: boolean; loadError: string; retry: StateNoticeProps['action']
  validation: ReadonlyMap<string, ValidationEntry>; writing: boolean; busy: boolean; writesBlocked: boolean
  onValidate: (row: GuardPackRow) => void; onActivate: (row: GuardPackRow) => Promise<void>; onSelect: (row: GuardPackRow) => void
}) {
  return (
      <section aria-labelledby="guardpacks-packs" data-testid="guardpacks-packs" className="space-y-3">
        <h2 id="guardpacks-packs" className="text-base font-semibold text-[color:var(--astra-ink)]">
          {t('guardPacks.packsTitle')}
        </h2>
        {!loading && loadError && <StateNotice state="error" message={loadError} action={retry} />}
        {!loading && !loadError && rows.length === 0 && (
          <StateNotice state="empty" message={t('guardPacks.emptyPacks')} />
        )}
        {!loading && !loadError && rows.length > 0 && (
          <DataTable
            columns={packColumns(t, activeVersion)}
            rows={rows}
            getRowId={rowKey}
            page={1}
            pageSize={Math.max(rows.length, 1)}
            onPageChange={() => { /* single-page inventory: the walk is unpaginated */ }}
            caption={t('guardPacks.packsCaption')}
            renderActions={row => {
              const key = rowKey(row)
              const entry = validation.get(key)
              return (
                <span className="flex flex-wrap gap-1">
                  <button
                    type="button"
                    className="btn-secondary"
                    disabled={busy || !reviewablePackRow(row) || entry?.kind === 'pending'}
                    data-testid={`guardpacks-validate-${key}`}
                    onClick={() => onValidate(row)}
                  >
                    {t('guardPacks.validate')}
                  </button>
                  <button
                    type="button"
                    className="btn-secondary"
                    disabled={writesBlocked || !entryReview(row, entry)}
                    data-testid={`guardpacks-activate-${key}`}
                    onClick={() => void onActivate(row)}
                  >
                    {t('guardPacks.activate')}
                  </button>
                  <button
                    type="button"
                    className="btn-secondary"
                    disabled={writing || !reviewablePackRow(row)}
                    data-testid={`guardpacks-simulate-pick-${key}`}
                    onClick={() => onSelect(row)}
                  >
                    {t('guardPacks.simulatePick')}
                  </button>
                </span>
              )
            }}
          />
        )}
        {Array.from(validation, ([dir, entry]) => (
          <ValidationVerdict key={dir} t={t} dir={dir} entry={entry} />
        ))}
      </section>
  )
}

function ValidationVerdict({ t, dir, entry }: { t: TFunc; dir: string; entry: ValidationEntry }) {
  if (entry.kind === 'pending') return null
  return (
    <div className="astra-panel px-4 py-3 text-sm text-[color:var(--astra-ink)]" data-testid={`guardpacks-validation-${dir}`}>
      <p role="status">
        {entry.kind === 'error'
          ? t('guardPacks.validationFailed', { message: entry.message ?? t('guardPacks.reviewInvalid') })
          : <>
            {t('guardPacks.validationOk', { pack: entry.review.packId, version: entry.review.version, detectors: entry.detectors })}
            <ManifestHash value={entry.review.manifestSha256} testId={`guardpacks-validation-manifest-sha256-${dir}`} />
          </>}
      </p>
      {entry.kind === 'success' && entry.review.signedCoverage && <SignedCoverage t={t} coverage={entry.review.signedCoverage} />}
    </div>
  )
}

function SignedCoverage({ t, coverage }: { t: TFunc; coverage: GuardPackCoverage }) {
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
  return (
    <details className="mt-3 border-t border-[color:var(--astra-rule)]" data-testid={`guardpacks-coverage-${coverage.pack_id}`}>
      <summary className="cursor-pointer py-2 font-medium text-[color:var(--astra-action)] focus-visible:outline-[color:var(--astra-focus)]">
        {t('guardPacks.coverage.title')}
      </summary>
      <dl className="grid grid-cols-[auto_minmax(0,1fr)] items-baseline gap-x-3 gap-y-1 text-xs">
        <dt className="text-[color:var(--astra-text-muted)]">{t('guardPacks.coverage.signer')}</dt>
        <dd><code dir="ltr" className="break-all">{coverage.key_id}</code></dd>
        <dt className="text-[color:var(--astra-text-muted)]">{t('guardPacks.coverage.digest')}</dt>
        <dd><code dir="ltr" className="break-all">{coverage.digest}</code></dd>
      </dl>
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
              <td className={`px-3 py-2 font-medium ${tones[row.state]}`}>{labels[row.state]}</td>
              <td className="whitespace-pre-wrap px-3 py-2 [overflow-wrap:anywhere]"><bdi>{row.reason}</bdi></td>
            </tr>
          ))}
        </tbody>
      </table>
    </details>
  )
}

function ManifestHash({ value, testId }: { value: string; testId: string }) {
  return (
    <span className="mt-1 flex items-baseline gap-2 text-xs" dir="ltr">
      <span className="shrink-0 text-[color:var(--astra-text-muted)]">SHA-256</span>
      <code className="select-text break-all" data-testid={testId} title={value}>{value}</code>
    </span>
  )
}

function PackSimulation({ t, row, sample, onSampleChange, simulation, error, disabled, onSimulate }: {
  t: TFunc; row: GuardPackRow | null; sample: string; onSampleChange: (sample: string) => void
  simulation: GuardPackSimulation | null; error: string; disabled: boolean; onSimulate: (row: GuardPackRow) => Promise<void>
}) {
  const input = useRef<HTMLTextAreaElement>(null)
  return (
      <section aria-labelledby="guardpacks-simulate" data-testid="guardpacks-simulate" className="space-y-3">
        <h2 id="guardpacks-simulate" className="text-base font-semibold text-[color:var(--astra-ink)]">
          {t('guardPacks.simulateTitle')}
        </h2>
        <p className="max-w-3xl text-sm text-[color:var(--astra-text-muted)]">{t('guardPacks.simulateIntro')}</p>
        {row ? (
          <div className="astra-panel space-y-3 px-4 py-4">
            <p className="text-sm font-medium text-[color:var(--astra-ink)]" data-testid="guardpacks-simulate-pack">
              {t('guardPacks.simulatePack', { pack: row.pack_id ?? row.dir, version: row.pack_version ?? '—' })}
            </p>
            <label className="block text-sm text-[color:var(--astra-ink)]" htmlFor="guardpacks-sample">
              {t('guardPacks.sampleLabel')}
            </label>
            <textarea
              ref={input}
              id="guardpacks-sample"
              className="control text-sm focus-visible:outline focus-visible:outline-[3px] focus-visible:outline-offset-[3px] focus-visible:outline-[color:var(--astra-focus)]"
              rows={4}
              value={sample}
              onChange={e => onSampleChange(e.target.value)}
              data-testid="guardpacks-sample-input"
            />
            <button
              type="button"
              className="btn-primary"
              disabled={disabled}
              data-testid="guardpacks-simulate-run"
              onClick={() => void onSimulate(row)}
            >
              {t('guardPacks.simulateRun')}
            </button>
            {error && <p role="alert" className="text-sm text-[color:var(--astra-ink)]" data-testid="guardpacks-simulate-error">{error}</p>}
            {simulation && <SimulationVerdict t={t} simulation={simulation} sample={sample} input={input} />}
          </div>
        ) : (
          <StateNotice state="empty" message={t('guardPacks.simulateNoPack')} />
        )}
      </section>
  )
}

type SampleField = HTMLTextAreaElement & {
  createValueRange?(start: number, end: number): { getBoundingClientRect(): DOMRect; disconnect(): void }
}

function estimatedFindingTop(field: HTMLTextAreaElement, start: number) {
  const style = getComputedStyle(field)
  const padding = parseFloat(style.paddingTop) + parseFloat(style.paddingBottom)
  const lineHeight = parseFloat(style.lineHeight) || (field.clientHeight - padding) / field.rows
  const columns = field.clientWidth / parseFloat(style.fontSize)
  const text = field.value
  let lines = 0, before = 0, weight = 0, precedingWeight = 0
  // Hard breaks are exact. Distribute the measured extra height across lines likely to wrap.
  for (let offset = 0; offset <= text.length;) {
    const newline = text.indexOf('\n', offset)
    const end = newline < 0 ? text.length : newline
    const length = end - offset
    const overflow = Math.max(0, length - columns)
    lines++
    if (end < start) before++
    weight += overflow
    precedingWeight += overflow * Math.min(1, Math.max(0, start - offset) / Math.max(1, length))
    offset = end + 1
  }
  const wrappedHeight = Math.max(0, field.scrollHeight - padding - lines * lineHeight)
  return before * lineHeight + (weight ? wrappedHeight * precedingWeight / weight : 0)
}

function scrollToFinding(field: HTMLTextAreaElement, start: number) {
  const box = field.getBoundingClientRect()
  const x = box.left + box.width / 2
  const y = box.top + box.height / 2
  let low = 0
  let high = field.scrollHeight - field.clientHeight
  // The caret at the viewport center tracks the rendered lines, including soft wraps.
  while (low < high) {
    const middle = Math.floor((low + high) / 2)
    field.scrollTop = middle
    const caret = field.ownerDocument.caretPositionFromPoint?.(x, y)
    if (caret?.offsetNode !== field) {
      field.scrollTop = estimatedFindingTop(field, start) - field.clientHeight / 2
      return
    }
    if (caret.offset < start) low = middle + 1
    else high = middle
  }
  field.scrollTop = low
}

function revealFinding(field: SampleField, start: number, end: number) {
  field.focus()
  field.setSelectionRange(start, end)
  if (field.scrollHeight <= field.clientHeight) return
  const marker = field.createValueRange?.(start, end)
  if (!marker) return scrollToFinding(field, start)
  const match = marker.getBoundingClientRect()
  marker.disconnect()
  const box = field.getBoundingClientRect()
  if (match.top < box.top || match.bottom > box.bottom) {
    field.scrollTop += match.top - box.top - Math.max(0, (field.clientHeight - match.height) / 2)
  }
}

function SimulationVerdict({ t, simulation, sample, input }: {
  t: TFunc; simulation: GuardPackSimulation; sample: string; input: RefObject<HTMLTextAreaElement>
}) {
  const ranges = useMemo(() => findingSelections(sample, simulation.findings), [sample, simulation.findings])
  const selected = useRef<[number, number] | null>(null)

  useEffect(() => {
    const field = input.current
    return () => {
      const range = selected.current
      if (field && range && field.selectionStart === range[0] && field.selectionEnd === range[1]) {
        field.setSelectionRange(range[1], range[1])
      }
    }
  }, [input, simulation])

  function select(range: [number, number]) {
    const field = input.current
    if (!field || field.value !== sample) return
    selected.current = range
    revealFinding(field, ...range)
  }

  return (
    <div className="space-y-2" data-testid="guardpacks-simulation">
      <p className="text-sm text-[color:var(--astra-ink)]" data-testid="guardpacks-simulation-total">
        {simulation.truncated
          ? t('guardPacks.simulationTruncated', { total: simulation.total_findings })
          : t('guardPacks.simulationTotal', { total: simulation.total_findings })}
      </p>
      {isManifestSha256(simulation.manifest_sha256) && (
        <ManifestHash value={simulation.manifest_sha256} testId="guardpacks-simulation-manifest-sha256" />
      )}
      {simulation.categories && simulation.categories.length > 0 && (
        <p className="text-sm text-[color:var(--astra-ink)]" data-testid="guardpacks-simulation-categories">
          {t('guardPacks.simulationCategories', { categories: simulation.categories.join(', ') })}
        </p>
      )}
      {simulation.findings.length > 0 && (
        <div className="space-y-1 text-sm">
          <p id="guardpacks-offsets" className="text-[color:var(--astra-text-muted)]">{t('guardPacks.findingOffsets')}</p>
          <ul aria-labelledby="guardpacks-offsets" className="space-y-1" data-testid="guardpacks-simulation-findings">
            {simulation.findings.map((finding, i) => {
              const range = ranges[i]
              const details = (
                <span dir="ltr" className="overflow-wrap-anywhere text-left">
                  <span className="font-[family-name:var(--astra-font-code)]">{finding.detector}</span>
                  {' · '}{finding.category}{' · '}[{offsetLabel(finding.start)}, {offsetLabel(finding.end)})
                </span>
              )
              return (
                <li key={i}>
                  {range ? (
                    <button type="button" aria-controls="guardpacks-sample" onClick={() => select(range)}
                      className="btn-secondary w-full justify-between gap-3 whitespace-normal py-2">
                      {details}
                      <span className="shrink-0 text-[color:var(--astra-action)]">{t('guardPacks.selectFinding')}</span>
                    </button>
                  ) : (
                    <div className="flex justify-between gap-3 px-4 py-2 text-[color:var(--astra-text-muted)]">
                      {details}
                      <span className="shrink-0">{t('guardPacks.findingUnavailable')}</span>
                    </div>
                  )}
                </li>
              )
            })}
          </ul>
        </div>
      )}
    </div>
  )
}

function offsetLabel(value: number) {
  return Number.isSafeInteger(value) ? value : '—'
}

function PackMutations({ t, outcome, disabled, onRollback }: {
  t: TFunc; outcome: MutationOutcome | null; disabled: boolean; onRollback: () => Promise<void>
}) {
  return (
      <section aria-labelledby="guardpacks-mutations" data-testid="guardpacks-mutations" className="space-y-3">
        <h2 id="guardpacks-mutations" className="text-base font-semibold text-[color:var(--astra-ink)]">
          {t('guardPacks.mutationsTitle')}
        </h2>
        <button
          type="button"
          className="btn-secondary"
          disabled={disabled}
          data-testid="guardpacks-rollback"
          onClick={() => void onRollback()}
        >
          {t('guardPacks.rollback')}
        </button>
        {outcome?.kind === 'activated' && (
          <p className="text-sm text-[color:var(--astra-ink)]" data-testid="guardpacks-outcome-activated">
            {t('guardPacks.activated', { active: outcome.activeVersion, previous: outcome.previousVersion })}
          </p>
        )}
        {outcome?.kind === 'rolledBack' && (
          <p className="text-sm text-[color:var(--astra-ink)]" data-testid="guardpacks-outcome-rolled-back">
            {t('guardPacks.rolledBack', { active: outcome.activeVersion, previous: outcome.previousVersion })}
          </p>
        )}
        {outcome?.kind === 'error' && (() => {
          const kindLabel: Record<GuardPackErrorView['kind'], string> = {
            notFound: t('guardPacks.errorKind.notFound'),
            conflict: t('guardPacks.errorKind.conflict'),
            conflictState: t('guardPacks.errorKind.conflictState'),
            storeFailure: t('guardPacks.errorKind.storeFailure'),
            unwired: t('guardPacks.errorKind.unwired'),
            http: t('guardPacks.errorKind.http'),
          }
          return (
            <div className="astra-panel space-y-1 px-4 py-3" data-testid="guardpacks-outcome-error">
              <p className="text-sm font-semibold text-[color:var(--astra-ink)]">{kindLabel[outcome.view.kind]}</p>
              <p className="text-sm text-[color:var(--astra-ink)]">{outcome.view.serverMessage}</p>
              {outcome.view.conflict && (
                <p className="text-sm text-[color:var(--astra-ink)]" data-testid="guardpacks-outcome-conflict-state">
                  {t('guardPacks.conflictLiveState', {
                    active: durableVersionLabel(outcome.view.conflict.active_version ?? ''),
                    previous: durableVersionLabel(outcome.view.conflict.previous_version ?? ''),
                  })}
                </p>
              )}
            </div>
          )
        })()}
      </section>
  )
}

function PackJournal({ t, outcome }: { t: TFunc; outcome: MutationOutcome | null }) {
  const [journal, setJournal] = useState<AuditLogEntry[] | null>(null)
  useEffect(() => {
    let alive = true
    listAuditLogs(1)
      .then(body => { if (alive) setJournal(filterGuardPackJournal(body.audit_logs ?? [])) })
      .catch(() => { if (alive) setJournal(null) })
    return () => { alive = false }
  }, [outcome])

  return (
      <section aria-labelledby="guardpacks-journal" data-testid="guardpacks-journal" className="space-y-3">
        <h2 id="guardpacks-journal" className="text-base font-semibold text-[color:var(--astra-ink)]">
          {t('guardPacks.journalTitle')}
        </h2>
        <p className="max-w-3xl text-sm text-[color:var(--astra-text-muted)]">{t('guardPacks.journalIntro')}</p>
        {journal === null
          ? <StateNotice state="error" message={t('guardPacks.journalUnavailable')} />
          : journal.length === 0
            ? <StateNotice state="empty" message={t('guardPacks.journalEmpty')} />
            : (
              <ul className="space-y-1 text-sm" data-testid="guardpacks-journal-entries">
                {journal.map(e => (
                  <li key={e.id} className="text-[color:var(--astra-ink)]">
                    <span className="font-[family-name:var(--astra-font-code)]">{e.action}</span>
                    {' · '}{e.details ?? ''}{' · '}{e.admin_name}{' · '}{e.timestamp}
                  </li>
                ))}
              </ul>
            )}
        <a href="#audit-log" className="text-sm font-medium text-[color:var(--astra-ink)] underline" data-testid="guardpacks-journal-link">
          {t('guardPacks.journalLink')}
        </a>
      </section>
  )
}

function StatusCell(props: { label: string; value: string; testId: string; children?: ReactNode }) {
  return (
    <div className="min-w-0">
      <p className="text-[12px] uppercase tracking-wide text-[color:var(--astra-text-muted)]">{props.label}</p>
      <p className="truncate font-medium text-[color:var(--astra-ink)]" data-testid={props.testId} title={props.value}>{props.value}</p>
      {props.children}
    </div>
  )
}

function rowKey(row: GuardPackRow): string {
  return row.dir
}

type TFunc = (key: string, params?: Record<string, unknown>) => string

function packColumns(t: TFunc, activeVersion: string): Array<DataTableColumn<GuardPackRow>> {
  const activeDir = activePackDir(activeVersion)
  return [
    { key: 'dir', header: t('guardPacks.colPack'), mono: true, sortable: false },
    { key: 'pack_version', header: t('guardPacks.colVersion'), mono: true, sortable: false },
    {
      key: 'signature_declared',
      header: t('guardPacks.colSignature'),
      sortable: false,
      render: row => t(row.signature_declared ? 'guardPacks.signatureDeclared' : 'guardPacks.signatureUnsigned'),
    },
    {
      key: 'state',
      header: t('guardPacks.colState'),
      sortable: false,
      render: row => (row.dir === activeDir && activeVersion === `${row.dir}@${row.pack_version}` ? t('guardPacks.stateActive') : '—'),
    },
    { key: 'error', header: t('guardPacks.colLoadError'), sortable: false, render: row => row.error ?? '' },
  ]
}
