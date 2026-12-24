import { useCallback, useId, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { fetchDimensionalComponents, hasNextDimensionalPage, type DimensionalPage } from '../api/dimensions'
import { ApiError } from '../api/transport'
import { StateNotice } from '../components/astra/StateNotice'
import { useScopedQuery } from '../hooks/useScopedQuery'

export function DimensionalComponents({ orgId }: { orgId: string }) {
  const { t } = useTranslation()
  const groupHelpId = useId()
  const [draft, setDraft] = useState('')
  const [request, setRequest] = useState('')
  const [draftGroup, setDraftGroup] = useState({ meter: '', unit: '' })
  const [group, setGroup] = useState(draftGroup)
  const [page, setPage] = useState(1)
  const key = JSON.stringify([orgId, request, group.meter, group.unit, page])
  const fetcher = useCallback(async (signal: AbortSignal) => {
    try {
      return await fetchDimensionalComponents(orgId, request, page, { signal, group: group.meter ? group : undefined })
    } catch (error) {
      if (error instanceof ApiError && (error.status === 403 || error.status === 404)) {
        throw new Error(t('dimensional.denied'))
      }
      throw error
    }
  }, [orgId, request, group, page, t])
  const q = useScopedQuery({ key, org: orgId, fetcher })
  const data = q.appliedKey === key && !q.loading && !q.error ? q.data : null

  return <section className="card space-y-4" aria-labelledby="dimensional-heading">
    <h2 id="dimensional-heading" className="text-lg font-semibold">{t('dimensional.title')}</h2>
    <p>{t('dimensional.description')}</p>
    <form onSubmit={e => { e.preventDefault(); setPage(1); setRequest(draft); setGroup(draftGroup) }} className="flex flex-wrap items-end gap-3">
      <label className="block">{t('dimensional.requestFilter')}
        <input className="control block" value={draft} onChange={e => setDraft(e.target.value)} />
      </label>
      <label className="block">{t('dimensional.meter')}
        <input className="control block" aria-describedby={groupHelpId} required={draftGroup.unit !== ''} value={draftGroup.meter}
          onChange={e => setDraftGroup({ ...draftGroup, meter: e.target.value })} />
      </label>
      <label className="block">{t('dimensional.unit')}
        <input className="control block" aria-describedby={groupHelpId} required={draftGroup.meter !== ''} value={draftGroup.unit}
          onChange={e => setDraftGroup({ ...draftGroup, unit: e.target.value })} />
      </label>
      <button className="btn-secondary" type="submit">{t('common.apply')}</button>
      <p id={groupHelpId} className="basis-full text-sm">{t('dimensional.pairHelp')}</p>
    </form>
    {q.loading && <StateNotice state="loading" message={t('dimensional.loading')} />}
    {q.error && <StateNotice state="error" message={q.error} action={{ label: t('common.retry'), onClick: () => q.load() }} />}
    {data && <DimensionalComponentsResult data={data} page={page} onPageChange={setPage} />}
  </section>
}

export function DimensionalComponentsResult({ data, page, onPageChange, showProvenance }: {
  data: DimensionalPage
  page: number
  onPageChange: (page: number) => void
  showProvenance?: boolean
}) {
  const { t } = useTranslation()
  const scope = <>
    <p>{t('dimensional.scope', { org: data.org_id, tenant: data.tenant_id, request: data.request_id || t('dimensional.allRequests') })}</p>
    {data.meter && <dl className="flex flex-wrap gap-x-2">
      <dt>{t('dimensional.meter')}:</dt><dd className="whitespace-pre-wrap">{data.meter}</dd>
      <dt>{t('dimensional.unit')}:</dt><dd className="whitespace-pre-wrap">{data.unit}</dd>
    </dl>}
  </>

  return <>
    {data.components.length === 0 ? <StateNotice state="empty" details={scope}
      message={data.total === 0 ? t('dimensional.empty') : t('dimensional.emptyPage', { total: data.total })} /> : <>
      {scope}
      <p>{t('dimensional.page', { page })}</p>
      <div className="overflow-x-auto"><table className="w-full text-sm">
        <caption className="sr-only">{t('dimensional.title')}</caption>
        <thead><tr><th scope="col">{t('dimensional.request')}</th><th scope="col">{t('dimensional.meter')}</th><th scope="col">{t('dimensional.value')}</th><th scope="col">{t('dimensional.unit')}</th><th scope="col">{t('dimensional.precision')}</th>{showProvenance && <th scope="col">{t('dimensional.presetProvenance')}</th>}</tr></thead>
        <tbody>{data.components.map(row => <tr key={JSON.stringify([row.event_id, row.component_id])}>
          <td>{row.request_id}</td><td className="whitespace-pre-wrap">{row.meter}</td><td>{row.quantity ?? t('common.unknown')}</td><td className="whitespace-pre-wrap">{row.unit}</td><td>{row.precision}</td>
          {showProvenance && <td>{row.method} · {row.factor_version ?? t('common.notRecorded')}</td>}
        </tr>)}</tbody>
      </table></div>
    </>}
    <div className="flex gap-3">
      <button type="button" className="btn-secondary" disabled={page === 1} onClick={() => onPageChange(page - 1)}>{t('dimensional.previous')}</button>
      <button type="button" className="btn-secondary" disabled={!hasNextDimensionalPage(data.total, page)} onClick={() => onPageChange(page + 1)}>{t('dimensional.next')}</button>
    </div>
  </>
}
