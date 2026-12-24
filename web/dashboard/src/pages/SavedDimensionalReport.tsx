import { useCallback, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import type { TFunction } from 'i18next'
import { fetchDimensionalReport, saveDimensionalReport, type DimensionalReportPage } from '../api/dimensions'
import { ApiError } from '../api/transport'
import { StateNotice } from '../components/astra/StateNotice'
import { useScopedQuery, type ScopedQueryApi } from '../hooks/useScopedQuery'
import { DimensionalComponentsResult } from './DimensionalComponents'

export async function loadSavedDimensionalReport(orgId: string, page: number, signal: AbortSignal, t: TFunction) {
  try {
    return await fetchDimensionalReport(orgId, page, { signal })
  } catch (error) {
    if (error instanceof ApiError && error.status === 404) throw new Error(t('dimensional.presetUnavailable'))
    if (error instanceof ApiError && error.status === 409) throw new Error(t('dimensional.presetReplace'))
    throw error
  }
}

export function SavedDimensionalReport({ orgId }: { orgId: string }) {
  const { t } = useTranslation()
  const [request, setRequest] = useState('')
  const [from, setFrom] = useState('')
  const [to, setTo] = useState('')
  const [page, setPage] = useState(1)
  const [revision, setRevision] = useState(0)
  const [saving, setSaving] = useState(false)
  const [saveError, setSaveError] = useState('')
  const key = JSON.stringify([orgId, page, revision])
  const fetcher = useCallback((signal: AbortSignal) => loadSavedDimensionalReport(orgId, page, signal, t), [orgId, page, t])
  const q = useScopedQuery({ org: orgId, key, fetcher, enabled: revision > 0 && !saving })

  const reopen = () => {
    setSaveError('')
    setPage(1)
    setRevision(value => value + 1)
  }

  const save = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    setSaving(true)
    setSaveError('')
    try {
      await saveDimensionalReport(orgId, { request_id: request, from, to })
      reopen()
    } catch (error) {
      setSaveError(error instanceof ApiError && error.status === 400 ? t('dimensional.presetInvalid') : t('dimensional.presetSaveFailed'))
    } finally {
      setSaving(false)
    }
  }

  return <section className="card space-y-4" aria-labelledby="saved-dimensional-report-heading">
    <h2 id="saved-dimensional-report-heading" className="text-lg font-semibold">{t('dimensional.presetTitle')}</h2>
    <p>{t('dimensional.presetHelp')}</p>
    <form onSubmit={save} className="flex flex-wrap items-end gap-3">
      <label>{t('dimensional.request')}<input className="control block" required maxLength={128} value={request} onChange={e => setRequest(e.target.value)} /></label>
      <label>{t('dimensional.presetFrom')}<input className="control block" required placeholder="2026-12-01T00:00:00Z" value={from} onChange={e => setFrom(e.target.value)} /></label>
      <label>{t('dimensional.presetTo')}<input className="control block" required placeholder="2026-12-02T00:00:00Z" value={to} onChange={e => setTo(e.target.value)} /></label>
      <button type="submit" className="btn-secondary" disabled={saving}>{t('dimensional.presetSave')}</button>
      <button type="button" className="btn-secondary" disabled={saving} onClick={reopen}>{t('dimensional.presetOpen')}</button>
    </form>
    <ReportResult query={q} scopeKey={key} saving={saving} saveError={saveError} page={page} onPageChange={setPage} />
  </section>
}

function ReportResult({ query, scopeKey, saving, saveError, page, onPageChange }: {
  query: ScopedQueryApi<DimensionalReportPage>
  scopeKey: string
  saving: boolean
  saveError: string
  page: number
  onPageChange: (page: number) => void
}) {
  const { t } = useTranslation()
  if (saving || query.loading) return <StateNotice state="loading" message={t('dimensional.loading')} />
  const error = saveError || (query.errorKey === scopeKey ? query.error : '')
  if (error) return <StateNotice state="error" message={error} />
  const data = query.data
  if (!data || query.appliedKey !== scopeKey) return null
  return <>
    <p>{t('dimensional.presetWindow', { version: data.definition_version, from: data.from, to: data.to, total: data.total })}</p>
    <DimensionalComponentsResult data={data} page={page} onPageChange={onPageChange} showProvenance />
  </>
}
