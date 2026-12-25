import { useCallback, useState, type FormEvent } from 'react'
import { useTranslation } from 'react-i18next'
import { dimensionalSlices, fetchDimensionalReport, type DimensionalReport } from '../../api/dimensionalReport'
import { useScopedQuery } from '../../hooks/useScopedQuery'

function reportParameters(form: HTMLFormElement): URLSearchParams {
  const params = new URLSearchParams()
  for (const [name, value] of new FormData(form)) {
    if (typeof value === 'string' && value !== '') params.set(name, value)
  }
  params.set('page', '1')
  return params
}

export function DimensionalReportSection({ org }: { org: string }) {
  const { t } = useTranslation()
  const [applied, setApplied] = useState<URLSearchParams | null>(null)
  const key = applied?.toString() ?? ''
  const fetcher = useCallback((signal: AbortSignal) => fetchDimensionalReport(new URLSearchParams(key), signal), [key])
  const read = useScopedQuery({ key, org, enabled: Boolean(applied), fetcher })

  function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    const params = reportParameters(event.currentTarget)
    params.set('org_id', org)
    if (params.toString() === key) read.load()
    else setApplied(params)
  }

  function move(page: number) {
    const params = new URLSearchParams(key)
    params.set('page', String(page))
    setApplied(params)
  }

  const report = read.appliedKey === key && !read.loading && !read.error ? read.data : null
  return (
    <section className="astra-panel flex flex-col gap-3 p-4" aria-labelledby="dimensional-report-title">
      <h2 id="dimensional-report-title" className="text-lg font-semibold text-[color:var(--astra-ink)]">
        {t('dimensionalreport.title')}
      </h2>
      <DimensionalReportForm submit={submit} />
      {read.loading && <p role="status">{t('dimensionalreport.loading')}</p>}
      {read.errorKey === key && read.error && <p role="alert">{read.error}</p>}
      {report && <DimensionalReportResult report={report} move={move} />}
    </section>
  )
}

function DimensionalReportForm({ submit }: { submit: (event: FormEvent<HTMLFormElement>) => void }) {
  const { t } = useTranslation()
  return (
    <form onSubmit={submit} className="flex flex-wrap items-end gap-3">
      <ReportInput name="tenant_id" label={t('dimensionalreport.tenant')} />
      <ReportInput name="meter" label={t('dimensionalreport.meter')} required />
      <ReportInput name="unit" label={t('dimensionalreport.unit')} required />
      <ReportInput name="from" label={t('dimensionalreport.from')} required />
      <ReportInput name="to" label={t('dimensionalreport.to')} required />
      <label>{t('dimensionalreport.slice')}
        <select className="input" name="slice" defaultValue="meter">
          {dimensionalSlices.map(slice => <option key={slice}>{slice}</option>)}
        </select>
      </label>
      <ReportInput name="group_key" label={t('dimensionalreport.groupfilter')} />
      <ReportInput name="pool" label={t('dimensionalreport.pool')} />
      <ReportInput name="page_size" label={t('dimensionalreport.pagesize')} />
      <button className="btn-secondary" type="submit">{t('dimensionalreport.apply')}</button>
    </form>
  )
}

function ReportInput({ name, label, required }: { name: string; label: string; required?: boolean }) {
  return <label>{label}<input className="input" name={name} required={required} maxLength={128} /></label>
}

function DimensionalReportResult({ report, move }: { report: DimensionalReport; move: (page: number) => void }) {
  const { t } = useTranslation()
  return (
    <div className="space-y-3">
      <p>{t('dimensionalreport.scope', { ...report, group_key: report.group_key ?? '—' })}</p>
      {report.attribution_basis && <p>{t('dimensionalreport.correlation')}</p>}
      <ReportTable caption={t('dimensionalreport.totals')} rows={report.groups} />
      {!report.groups.length && <p>{t('dimensionalreport.empty')}</p>}
      <div className="flex gap-3">
        <button className="btn-secondary" type="button" disabled={report.page <= 1} onClick={() => move(report.page - 1)}>
          {t('dimensionalreport.previous')}
        </button>
        <button className="btn-secondary" type="button" disabled={report.page * report.page_size >= report.total_groups} onClick={() => move(report.page + 1)}>
          {t('dimensionalreport.next')}
        </button>
      </div>
      {report.allocation && <PoolResult pool={report.pool ?? ''} allocation={report.allocation} />}
    </div>
  )
}

function PoolResult({ pool, allocation }: { pool: string; allocation: NonNullable<DimensionalReport['allocation']> }) {
  const { t } = useTranslation()
  const amounts = [
    { key: t('dimensionalreport.pooltotal'), ...allocation.total },
    { key: t('dimensionalreport.unallocated'), ...allocation.unallocated },
  ]
  return <>
    <ReportTable caption={t('dimensionalreport.reconciliation', { pool })} rows={amounts} />
    <ReportTable caption={t('dimensionalreport.shares')} rows={allocation.shares} />
    {!allocation.shares.length && <p>{t('dimensionalreport.noshares')}</p>}
  </>
}

function ReportTable({ caption, rows }: { caption: string; rows: DimensionalReport['groups'] }) {
  const { t } = useTranslation()
  return (
    <table className="w-full text-sm">
      <caption>{caption}</caption>
      <thead><tr>
        <th scope="col">{t('dimensionalreport.group')}</th>
        <th scope="col">{t('dimensionalreport.quantity')}</th>
        <th scope="col">{t('dimensionalreport.unit')}</th>
        <th scope="col">{t('dimensionalreport.coverage')}</th>
      </tr></thead>
      <tbody>{rows.map(row => <tr key={row.key ?? ''}>
        <th scope="row">{row.key ?? t('dimensionalreport.unknown')}</th>
        <td>{row.quantity ?? t('dimensionalreport.unknown')}</td><td>{row.unit}</td><td>{row.coverage}</td>
      </tr>)}</tbody>
    </table>
  )
}
