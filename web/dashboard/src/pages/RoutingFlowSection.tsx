import { useId, useMemo, useState, useSyncExternalStore } from 'react'
import { useTranslation } from 'react-i18next'
import { getRoutingFlow, ROUTING_FLOW_LIMIT, type RoutingFlowCounts, type RoutingFlowPage, type RoutingFlowRow, type RoutingFlowScope } from '../api/routing'
import { StateNotice } from '../components/astra/StateNotice'
import { useScopedRead } from '../hooks/useScopedRead'
import { subscribeGlobalScope, type GlobalScopeState } from '../lib/globalScope'
import { formatNumber, uiLocale } from '../i18n/format'
import { formatPercentRatio } from '../lib/analyticsQuery'
import { describeFlowPage, flowRowId, layoutRoutingFlow, routingFlowScope } from './routingFlowModel'

const muted = 'text-sm text-[color:var(--astra-text-muted)]'
const scrollFrame = 'astra-panel overflow-auto focus-visible:outline focus-visible:outline-[3px] focus-visible:outline-[color:var(--astra-focus)]'
const pagerButton = 'btn-secondary aria-disabled:cursor-not-allowed aria-disabled:text-[color:var(--astra-text-muted)]'

function subscribeHash(listener: () => void) {
  window.addEventListener('hashchange', listener)
  const unsubscribe = subscribeGlobalScope(listener)
  return () => { window.removeEventListener('hashchange', listener); unsubscribe() }
}

export function RoutingFlowSection({ scope }: { scope: Pick<GlobalScopeState, 'org' | 'from' | 'to'> }) {
  const { t } = useTranslation()
  const title = useId()
  const hash = useSyncExternalStore(subscribeHash, () => window.location.hash.split('?')[1] ?? '')
  const selection = routingFlowScope(scope, new URLSearchParams(hash))
  const scopeKey = JSON.stringify(selection)
  return (
    <section className="min-w-0 space-y-3" aria-labelledby={title}>
      <h2 id={title} className="text-base font-semibold">{t('routingFlow.title')}</h2>
      <p className={muted}>{t('routingFlow.source')}</p>
      <FlowRead key={scopeKey} scopeKey={scopeKey} selection={selection} />
    </section>
  )
}

function flowFailure(status: number | undefined, t: ReturnType<typeof useTranslation>['t']) {
  if (status === 400) return t('routingFlow.invalid')
  if (status === 401 || status === 403) return t('routingMap.actualSessionRequired')
  if (status === 404) return t('routingMap.actualNoAccess')
  return t('routingFlow.failed')
}

function FlowRead({ scopeKey, selection }: { scopeKey: string; selection: RoutingFlowScope }) {
  const { t } = useTranslation()
  const [offset, setOffset] = useState(0)
  const { view, retry } = useScopedRead([scopeKey, String(offset)], signal => getRoutingFlow(selection, offset, { signal }))
  const pending = view.phase === 'idle' || view.phase === 'loading'
  const next = view.phase === 'ready' ? view.data?.next_offset ?? null : null
  return (
    <>
      <div className="flex flex-wrap items-center gap-2">
        <button type="button" className={pagerButton} aria-disabled={pending} onClick={() => { if (!pending) retry() }}>
          {t('freshness.refresh')}
        </button>
        <button type="button" className={pagerButton} aria-disabled={offset === 0} onClick={() => setOffset(Math.max(0, offset - ROUTING_FLOW_LIMIT))}>
          {t('dimensional.previous')}
        </button>
        <button type="button" className={pagerButton} aria-disabled={next === null} onClick={() => { if (next !== null) setOffset(next) }}>
          {t('dimensional.next')}
        </button>
      </div>
      <p className={muted} role="status">{t('routingFlow.page', { page: formatNumber(1 + Math.floor(offset / ROUTING_FLOW_LIMIT)), limit: formatNumber(ROUTING_FLOW_LIMIT) })}</p>
      {pending && <StateNotice state={view.data ? 'stale' : 'loading'} />}
      {view.phase === 'failed' && <StateNotice state="error" message={flowFailure(view.failure?.status, t)} action={{ label: t('common.retry'), onClick: retry }} />}
      {view.data && <FlowResult page={view.data} />}
    </>
  )
}

function FlowResult({ page }: { page: RoutingFlowPage }) {
  const { t } = useTranslation()
  const facts = describeFlowPage(page)
  const bounds = <bdi dir="ltr" className="[overflow-wrap:anywhere]">[{page.from}, {page.to})</bdi>
  return (
    <>
      <p className={muted}>{t('routingFlow.window')} {bounds}</p>
      <FlowFilters page={page} />
      <FlowCoverage page={page} facts={facts} />
      {facts.state === 'empty-window' && <StateNotice state="empty" message={t('routingFlow.empty')} />}
      {facts.state === 'empty-page' && <StateNotice state="partial" message={t('routingFlow.emptyPage')} />}
      {facts.state === 'rows' && <><FlowChart rows={page.rows} /><FlowTable rows={page.rows} /></>}
    </>
  )
}

function FlowFilters({ page }: { page: RoutingFlowPage }) {
  const { t } = useTranslation()
  const active = [
    [t('routingFlow.route'), page.route], [t('routingFlow.agent'), page.agent_id],
    [t('routingFlow.requested'), page.model_requested], [t('routingFlow.used'), page.model_used],
  ].filter(([, value]) => value)
  if (active.length === 0) return null
  return (
    <dl className={`${muted} flex flex-wrap gap-x-4`}>
      {active.map(([label, value]) => <div key={label} className="flex flex-wrap gap-x-1"><dt>{label}:</dt><dd className="[overflow-wrap:anywhere]"><bdi>{value}</bdi></dd></div>)}
    </dl>
  )
}

function FlowCoverage({ page, facts }: { page: RoutingFlowPage; facts: ReturnType<typeof describeFlowPage> }) {
  const { t } = useTranslation()
  const share = facts.attributionShare === null ? t('routingFlow.noShare') : formatPercentRatio(facts.attributionShare, uiLocale())
  const counts = (c: RoutingFlowCounts) => ({
    terminal: formatNumber(c.terminal_rows), attributed: formatNumber(c.attributed_rows), unattributed: formatNumber(c.unattributed_rows),
  })
  return (
    <>
      <p className={muted}>{t('routingFlow.coverage', { ...counts(page.coverage), share })}</p>
      {facts.partial && <StateNotice state="partial" message={t('routingFlow.partial')} />}
      {facts.paged && <p className={muted}>{t('routingFlow.pageCounts', counts(facts.pageCounts))}</p>}
      {page.coverage.provider_identity === 'not_recorded' && facts.state === 'rows' && <p className={muted}>{t('routingFlow.providerGap')}</p>}
    </>
  )
}

function FlowTable({ rows }: { rows: RoutingFlowRow[] }) {
  const { t } = useTranslation()
  const caption = useId()
  const unknown = t('routingFlow.unknown')
  const headers = [t('routingFlow.route'), t('routingFlow.agent'), t('routingFlow.requested'), t('routingFlow.used'),
    t('routingMap.colProvider'), t('routingFlow.attribution'), t('routingFlow.terminal'), t('routingFlow.attributed'), t('routingFlow.unattributed')]
  const attribution = new Map([
    ['client_terminal', t('routingFlow.clientTerminal')], ['cache', t('routingFlow.cache')], ['judge', t('routingFlow.judge')],
    ['shadow_invocation', t('routingFlow.shadowInvocation')], ['late', t('routingFlow.late')],
    ['terminal_unknown', t('routingFlow.terminalUnknown')], ['unlinked', t('routingFlow.unlinked')],
  ])
  return (
    <div role="region" aria-labelledby={caption} tabIndex={0} className={`${scrollFrame} max-h-[65vh]`}>
      <table className="table-astra">
        <caption className="sr-only" id={caption}>{t('routingFlow.table')}</caption>
        <thead><tr>{headers.map((header, i) => <th key={header} scope="col" className={i >= 6 ? '!text-end' : undefined}>{header}</th>)}</tr></thead>
        <tbody>{rows.map(row => (
          <tr key={flowRowId(row)}>
            {[row.route, row.agent_id, row.model_requested, row.model_used, row.provider].map((value, i) => (
              <td key={i} className="[overflow-wrap:anywhere]"><bdi>{value ?? unknown}</bdi></td>
            ))}
            <td>{attribution.get(row.attribution) ?? row.attribution}</td>
            {[row.terminal_rows, row.attributed_rows, row.unattributed_rows].map((count, i) => (
              <td key={i} className="text-end tabular-nums">{formatNumber(count)}</td>
            ))}
          </tr>
        ))}</tbody>
      </table>
    </div>
  )
}

const STAGE_X = [10, 330, 650]
type Band = { top: number; width: number }

function ribbonPath([a, b, c]: Band[]): string {
  const [x, y, z] = STAGE_X
  const ab = (x + y) / 2
  const bc = (y + z) / 2
  const lowA = a.top + a.width
  const lowB = b.top + b.width
  const lowC = c.top + c.width
  return `M ${x} ${a.top} C ${ab} ${a.top} ${ab} ${b.top} ${y} ${b.top} S ${bc} ${c.top} ${z} ${c.top}
    V ${lowC} C ${bc} ${lowC} ${bc} ${lowB} ${y} ${lowB} S ${ab} ${lowA} ${x} ${lowA} Z`
}

function FlowChart({ rows }: { rows: RoutingFlowRow[] }) {
  const { t } = useTranslation()
  const legend = useId()
  const chart = useMemo(() => layoutRoutingFlow(rows), [rows])
  const stages = [t('routingFlow.route'), t('routingFlow.requested'), t('routingFlow.destination')]
  const unknown = t('routingFlow.unknown')
  return (
    <figure className="space-y-2">
      <figcaption id={legend} className={muted}>{t('routingFlow.legend')}</figcaption>
      <div role="region" aria-label={t('routingFlow.chart')} tabIndex={0} className={`${scrollFrame} max-h-[45vh]`} dir="ltr">
        <div className="sticky top-0 z-10 grid w-[960px] grid-cols-3 bg-[color:var(--astra-surface-muted)] text-sm font-medium" aria-hidden="true">
          {stages.map(label => <div key={label} className="px-3 py-2">{label}</div>)}
        </div>
        <svg width={960} height={chart.height + 16} role="img" aria-label={t('routingFlow.chart')} aria-describedby={legend}>
          <g transform="translate(0 8)" aria-hidden="true">
            {chart.ribbons.map(({ id, bands }) => (
              <path key={id} d={ribbonPath(bands)} fill="var(--astra-accent)" fillOpacity={0.78} />
            ))}
            {chart.stages.map((nodes, i) => nodes.map(node => (
              <g key={`${i}:${node.id}`}>
                <rect x={STAGE_X[i] - 4} y={node.top} width={8} height={node.width} fill="var(--astra-action)" />
                <foreignObject x={STAGE_X[i] + 6} y={node.top} width={288} height={24}>
                  <div className="inline-flex max-w-full gap-2 rounded bg-[color:var(--astra-surface)] px-1 text-xs leading-6 text-[color:var(--astra-ink)]">
                    {node.labels.map((label, part) => <bdi key={part} className="max-w-[16ch] truncate" title={label ?? unknown}>{label ?? unknown}</bdi>)}
                  </div>
                </foreignObject>
              </g>
            )))}
          </g>
        </svg>
      </div>
    </figure>
  )
}
