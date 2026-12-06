//   - failover chains as a table (model → fallback → failovers, the order
//     the gateway assembles attempts), with the computed configuration
//     warnings (cycle / missing / disabled target) both as a dedicated
//     panel and as per-row chips — the API's warnings are the single
//     source, the UI never re-derives them;
//   - aliases and routing rules with their target warnings;
//   - provider health over the shared period: per-provider aggregates with
//     a plain-SVG traffic sparkline (requests by model — no chart library)
//     and the per-provider×model rows with p50/p95 and the last error;
//   - recorded request paths (/routing/actual): the requested → used model
//     edges a rolling lookback window logged, with counts and shares and
//     the API's own coverage numbers — never re-derived client-side. The
//     read takes a lookback length, not start/end bounds, so the panel
//     states the bounds the server reports, and a row's drill-down opens
//     the explorer pinned to those bounds;
//   - the routing snapshot (/routing/snapshot): the enabled overrides in
//     evaluation order plus the capture time — a point-in-time read of the
//     stored configuration, not a live evaluation of any request.
// Every model row and health-model row drills into the request explorer with
// a standalone model clause and only the relevant org/window scope.
//
// Scope safety: every read on this page goes through useScopedRead, whose
// state is bound to the scope key it was read under. Switching the org or
// the window therefore never shows the previous scope's data — not while
// the new read is in flight, not when it fails, and not from a late
// response of a superseded read.

import { useMemo, useState } from 'react'
import { useTranslation } from 'react-i18next'
import {
  getRoutingActual, getRoutingMap, getProviderHealth, getRoutingSnapshot, healthPeriodParam, chainSteps,
  type RoutingMap, type RoutingMapModel, type RoutingMapRule, type RoutingMapWarning,
  type RoutingActualEdge, type RoutingActualReport, type RoutingActiveOverride, type RoutingSnapshotReport,
  type ProviderHealth, type ProviderHealthModel, type ProviderHealthReport,
} from '../api/routing'
import { PageHeader } from '../components/astra/PageHeader'
import { StateNotice } from '../components/astra/StateNotice'
import { RoutingGraphSection } from '../components/astra/RoutingGraph'
import { DataTable, type DataTableColumn } from '../components/astra/DataTable'
import { GlobalScopeBar } from '../components/GlobalScopeBar'
import { useScopedRead } from '../hooks/useScopedRead'
import { useGlobalScope } from '../hooks/useGlobalScope'
import { currentHashQuery } from '../lib/inspectUrl'
import { explorerLink } from '../lib/explorerLink'
import { parseYQL, quoteYqlValue } from '../lib/queryLang'
import { missingTargetNames } from '../lib/routingTopology'
import { type ReadFailure, type ScopedRead } from '../lib/scopedRead'
import { formatPercentRatio } from '../lib/analyticsQuery'
import { formatDateTime, formatNumber, uiLocale } from '../i18n/format'
import { edgeDrillParams, edgeRowId, recordedWindow, type DrillFilter, type RecordedWindow, type ScopeWindow } from './routingMapModel'

type T = ReturnType<typeof useTranslation>['t']

/** Localized category for a stable warning code; unknown codes stay data. */
function warnLabel(code: string, t: T): string {
  switch (code) {
    case 'chain_cycle':
      return t('routingMap.warnCycle')
    case 'chain_target_missing':
    case 'alias_target_missing':
    case 'rule_target_missing':
      return t('routingMap.warnTargetMissing')
    case 'chain_target_disabled':
    case 'alias_target_disabled':
    case 'rule_target_disabled':
      return t('routingMap.warnTargetDisabled')
    default:
      return code
  }
}

function scopeLabel(scope: string, t: T): string {
  switch (scope) {
    case 'model':
      return t('routingMap.scopeModel')
    case 'alias':
      return t('routingMap.scopeAlias')
    case 'rule':
      return t('routingMap.scopeRule')
    default:
      return scope
  }
}

export function RoutingMapPage() {
  const { t } = useTranslation()
  const gs = useGlobalScope()
  const org = gs.org.trim()
  const scopeWindow: ScopeWindow = { period: gs.period, from: gs.from, to: gs.to }
  // Health and recorded paths are read by lookback length, not by start/end
  // bounds: a custom window lends only its span, and the server reports the
  // bounds it actually read.
  const lookback = healthPeriodParam(scopeWindow.period, scopeWindow.from, scopeWindow.to)

  const map = useScopedRead([org], signal => getRoutingMap(org, { signal }))
  const health = useScopedRead([org, lookback], signal => getProviderHealth(org, lookback, { signal }))
  const mapData = map.view.data
  const healthData = health.view.data

  // Warnings grouped by `${scope}:${source}` — the row-level chip lookup.
  const warningsBySource = useMemo(() => {
    const idx = new Map<string, RoutingMapWarning[]>()
    for (const w of mapData?.warnings ?? []) {
      const key = `${w.scope}:${w.source}`
      const list = idx.get(key)
      if (list) list.push(w)
      else idx.set(key, [w])
    }
    return idx
  }, [mapData])
  const warningsFor = (scope: string, source: string): RoutingMapWarning[] =>
    warningsBySource.get(`${scope}:${source}`) ?? []

  const modelRows = useMemo(
    () => (healthData?.providers ?? []).flatMap(p => p.models.map(m => ({ ...m, provider: p.provider }))),
    [healthData],
  )

  // Configured-but-unregistered targets: the honest input behind the partial
  // notice (phantoms in the graph, missing rows in the tables).
  const missingTargets = useMemo(() => (mapData === null ? [] : missingTargetNames(mapData)), [mapData])

  return (
    <div className="space-y-6">
      <PageHeader title={t('routingMap.title')} purpose={t('routingMap.purpose')} />
      <GlobalScopeBar fields={['org', 'period']} />
      {!org && <StateNotice state="not-loaded" message={t('routingMap.notLoaded')} />}
      {org && (
        <div className="space-y-6">
          <MapStatusBlock read={map.view} onRetry={map.retry} />
          {mapData !== null && (map.view.phase === 'ready' || map.view.phase === 'loading') && (
            <>
              <MissingTargetsNotice names={missingTargets} />
              <WarningsPanel warnings={mapData.warnings} />
              {/* The configuration-topology visualizer (alias → rule →
                  model → provider lanes, olive selected path). The tables
                  below carry the same payload — the graph is the visual
                  alternative, not a second data source. */}
              <RoutingGraphSection map={mapData} />
              <ChainsSection map={mapData} warningsFor={warningsFor} org={org} />
              <AliasesSection map={mapData} warningsFor={warningsFor} org={org} />
              <RulesSection map={mapData} warningsFor={warningsFor} org={org} />
            </>
          )}

          {health.view.phase === 'failed' && <StateNotice state="error" message={t('routingMap.healthFailed')} />}
          {health.view.phase === 'loading' && <StateNotice state="loading" />}
          {health.view.phase === 'ready' && healthData && (
            <HealthSection health={healthData} modelRows={modelRows} org={org} />
          )}

          {/* Recorded traffic and the point-in-time snapshot sit below the
              configuration views — the graph and tables above show what is
              configured, these show what was logged and what was active
              when the snapshot was captured. */}
          <ActualPanel org={org} lookback={lookback} scope={scopeWindow} />
          <SnapshotPanel org={org} />
        </div>
      )}
    </div>
  )
}

// ===== Configuration warnings =====

function WarningsPanel({ warnings }: { warnings: RoutingMapWarning[] }) {
  const { t } = useTranslation()
  if (warnings.length === 0) {
    return <StateNotice state="empty" title={t('routingMap.warningsTitle')} message={t('routingMap.noWarnings')} />
  }
  return (
    <section className="astra-panel flex flex-col gap-2 px-4 py-4" data-testid="routing-warnings" aria-label={t('routingMap.warningsTitle')}>
      <h2 className="flex items-center gap-2 text-base font-semibold" style={{ color: 'var(--astra-warning)' }}>
        <span aria-hidden="true">△</span>
        {t('routingMap.warningsTitle')}
      </h2>
      <ul className="space-y-1">
        {warnings.map((w, i) => (
          <li
            key={`${w.scope}:${w.source}:${w.code}:${w.target ?? ''}:${i}`}
            data-testid="routing-warning"
            className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5 text-sm"
          >
            <span className="font-medium" style={{ color: 'var(--astra-warning)' }}>{warnLabel(w.code, t)}</span>
            <span className="text-[color:var(--astra-text-muted)]">{scopeLabel(w.scope, t)}</span>
            <span className="overflow-wrap-anywhere min-w-0" style={{ font: '13px/1.5 var(--astra-font-code)' }}>
              {w.source}{w.target ? ` → ${w.target}` : ''}
            </span>
            <span className="overflow-wrap-anywhere min-w-0 text-[color:var(--astra-text-muted)]">{w.message}</span>
          </li>
        ))}
      </ul>
    </section>
  )
}

function WarnChips({ warnings }: { warnings: RoutingMapWarning[] }) {
  const { t } = useTranslation()
  if (warnings.length === 0) return <span className="text-[color:var(--astra-text-muted)]" aria-label={t('routingMap.noWarnings')}>—</span>
  return (
    <span className="flex flex-wrap gap-1">
      {warnings.map((w, i) => (
        <span
          key={`${w.code}:${w.target ?? ''}:${i}`}
          title={w.message}
          data-testid={`routing-warning-chip-${w.code}`}
          className="rounded border px-1.5 py-0.5 text-xs"
          style={{ color: 'var(--astra-warning)', borderColor: 'var(--astra-warning)' }}
        >
          ▲ {warnLabel(w.code, t)}{w.target ? `: ${w.target}` : ''}
        </span>
      ))}
    </span>
  )
}

// ===== Failover chains =====

function ChainView({ steps }: { steps: string[] }) {
  return (
    <span className="overflow-wrap-anywhere" style={{ font: '13px/1.6 var(--astra-font-code)' }}>
      {steps.map((s, i) => (
        <span key={`${s}:${i}`}>
          {i > 0 && <span aria-hidden="true" className="mx-1 text-[color:var(--astra-text-muted)]">→</span>}
          {s}
        </span>
      ))}
    </span>
  )
}

function StatusChip({ enabled, t }: { enabled: boolean; t: T }) {
  const color = enabled ? 'var(--astra-success)' : 'var(--astra-text-muted)'
  return (
    <span className="inline-flex items-center gap-1 text-sm" style={{ color }}>
      <span aria-hidden="true">{enabled ? '●' : '○'}</span>
      {enabled ? t('routingMap.statusEnabled') : t('routingMap.statusDisabled')}
    </span>
  )
}

/** The explicit "nothing was recorded" mark; never an empty cell or an empty link. */
function NotRecorded() {
  const { t } = useTranslation()
  return <span className="text-[color:var(--astra-text-muted)]" aria-label={t('common.notRecorded')}>—</span>
}

function literalModelQuery(model: string): string | null {
  const parsed = parseYQL(`model = ${quoteYqlValue(model)}`)
  if (!model.trim() || !parsed.ok || parsed.root?.kind !== 'clause' || parsed.root.values[0] !== model) return null
  return parsed.canonical
}

function requestsHref(filter: DrillFilter, org: string, scope: ScopeWindow): string | null {
  const query = literalModelQuery(filter.model)
  if (!query) return null
  const window = 'from' in filter ? filter : scope.period === 'custom' ? scope : undefined
  const params = new URLSearchParams(explorerLink({
    org,
    from: window?.from,
    to: window?.to,
    yql: query,
  }).split('?')[1] ?? '')
  if (!window) params.set('period', scope.period)
  const locale = currentHashQuery().get('locale')
  if (locale) params.set('locale', locale)
  return `#requests-explorer?${params.toString()}`
}

/** A recorded-path link starts from its own scope, not the current page's filters. */
function RequestsLink({ filter, org }: { filter: DrillFilter | null; org: string }) {
  const { t } = useTranslation()
  const scope = useGlobalScope()
  if (filter === null) return <NotRecorded />
  const href = requestsHref(filter, org, scope)
  if (!href) return <NotRecorded />
  return (
    <a
      href={href}
      className="underline decoration-dotted underline-offset-2"
      data-testid={`routing-requests-${filter.model ?? ''}`}
    >
      {t('routingMap.openRequests')}
    </a>
  )
}

function ChainsSection({ map, warningsFor, org }: {
  map: RoutingMap
  warningsFor: (scope: string, source: string) => RoutingMapWarning[]
  org: string
}) {
  const { t } = useTranslation()
  const [page, setPage] = useState(1)
  const columns: DataTableColumn<RoutingMapModel>[] = [
    {
      key: 'model_name', header: t('routingMap.colModel'), type: 'text', mono: true,
      render: m => <span title={m.display_name}>{m.model_name}</span>,
    },
    { key: 'provider', header: t('routingMap.colProvider'), type: 'text', mono: true },
    {
      key: 'enabled', header: t('routingMap.colStatus'), type: 'number',
      getSortValue: m => (m.enabled ? 1 : 0),
      render: m => <StatusChip enabled={m.enabled} t={t} />,
    },
    {
      key: 'chain', header: t('routingMap.colChain'), type: 'text',
      headerHint: t('routingMap.chainsHint'),
      getSortValue: m => chainSteps(m).join(' → '),
      render: m => <ChainView steps={chainSteps(m)} />,
    },
    {
      key: 'warnings', header: t('routingMap.colWarnings'), sortable: false,
      render: m => <WarnChips warnings={warningsFor('model', m.model_name)} />,
    },
  ]
  return (
    <section className="space-y-2">
      <h2 className="text-base font-semibold">{t('routingMap.chainsTitle')}</h2>
      <p className="text-sm text-[color:var(--astra-text-muted)]">{t('routingMap.chainsHint')}</p>
      <DataTable
        columns={columns}
        rows={map.models}
        getRowId={m => m.model_name}
        page={page}
        pageSize={50}
        onPageChange={setPage}
        caption={t('routingMap.chainsTitle')}
        empty={t('routingMap.emptyChains')}
        renderActions={m => <RequestsLink filter={{ model: m.model_name }} org={org} />}
      />
    </section>
  )
}

// ===== Aliases and routing rules =====

function AliasesSection({ map, warningsFor, org }: {
  map: RoutingMap
  warningsFor: (scope: string, source: string) => RoutingMapWarning[]
  org: string
}) {
  const { t } = useTranslation()
  const [page, setPage] = useState(1)
  const columns: DataTableColumn<{ alias: string; target_model: string }>[] = [
    { key: 'alias', header: t('routingMap.colAlias'), type: 'text', mono: true },
    { key: 'target_model', header: t('routingMap.colTarget'), type: 'text', mono: true },
    {
      key: 'warnings', header: t('routingMap.colWarnings'), sortable: false,
      render: r => <WarnChips warnings={warningsFor('alias', r.alias)} />,
    },
  ]
  return (
    <section className="space-y-2">
      <h2 className="text-base font-semibold">{t('routingMap.aliasesTitle')}</h2>
      <DataTable
        columns={columns}
        rows={map.aliases}
        getRowId={a => a.alias}
        page={page}
        pageSize={50}
        onPageChange={setPage}
        caption={t('routingMap.aliasesTitle')}
        empty={t('routingMap.emptyAliases')}
        renderActions={a => <RequestsLink filter={{ model: a.target_model }} org={org} />}
      />
    </section>
  )
}

function RulesSection({ map, warningsFor, org }: {
  map: RoutingMap
  warningsFor: (scope: string, source: string) => RoutingMapWarning[]
  org: string
}) {
  const { t } = useTranslation()
  const [page, setPage] = useState(1)
  const columns: DataTableColumn<RoutingMapRule>[] = [
    { key: 'match_expr', header: t('routingMap.colRule'), type: 'text', mono: true },
    { key: 'priority', header: t('routingMap.colPriority'), type: 'number', align: 'right' },
    {
      key: 'enabled', header: t('routingMap.colEnabled'), type: 'number',
      getSortValue: r => (r.enabled ? 1 : 0),
      render: r => <StatusChip enabled={r.enabled} t={t} />,
    },
    { key: 'target_model', header: t('routingMap.colTarget'), type: 'text', mono: true },
    {
      key: 'warnings', header: t('routingMap.colWarnings'), sortable: false,
      render: r => <WarnChips warnings={warningsFor('rule', r.id)} />,
    },
  ]
  return (
    <section className="space-y-2">
      <h2 className="text-base font-semibold">{t('routingMap.rulesTitle')}</h2>
      <DataTable
        columns={columns}
        rows={map.rules}
        getRowId={r => r.id}
        page={page}
        pageSize={50}
        onPageChange={setPage}
        caption={t('routingMap.rulesTitle')}
        empty={t('routingMap.emptyRules')}
        renderActions={r => <RequestsLink filter={{ model: r.target_model }} org={org} />}
      />
    </section>
  )
}

// ===== Provider health =====

// Plain-SVG traffic sparkline: one bar per model (∝ requests), warning-tinted
// when the model served errors. No chart library — the numbers stay in the
// neighboring columns; the bars only shape the mix.
function TrafficSpark({ models }: { models: ProviderHealthModel[] }) {
  const { t } = useTranslation()
  const shown = models.slice(0, 12)
  if (shown.length === 0) return <span className="text-[color:var(--astra-text-muted)]">—</span>
  const max = Math.max(1, ...shown.map(m => m.requests))
  const bw = 8
  const gap = 2
  const h = 24
  return (
    <svg
      role="img"
      aria-label={t('routingMap.sparkAria', {
        breakdown: models.map(m => `${m.model} ${m.requests}`).join(', '),
      })}
      width={shown.length * (bw + gap)}
      height={h}
      className="align-middle"
    >
      {shown.map((m, i) => {
        const bh = Math.max(2, Math.round((m.requests / max) * (h - 2)))
        return (
          <rect
            key={m.model}
            x={i * (bw + gap)}
            y={h - bh}
            width={bw}
            height={bh}
            rx="1"
            fill={m.errors > 0 ? 'var(--astra-warning)' : 'var(--astra-accent)'}
          >
            <title>{`${m.model}: ${m.requests}`}</title>
          </rect>
        )
      })}
    </svg>
  )
}

type HealthModelRow = ProviderHealthModel & { provider: string }

function LastErrorCell({ row }: { row: HealthModelRow }) {
  const { t } = useTranslation()
  if (!row.last_error) {
    return <span className="text-[color:var(--astra-text-muted)]" aria-label={t('common.notRecorded')}>—</span>
  }
  return (
    <span className="flex min-w-0 flex-col">
      <span className="overflow-wrap-anywhere min-w-0" title={row.last_error}>{row.last_error}</span>
      {row.last_error_at && (
        <span className="text-xs text-[color:var(--astra-text-muted)]">{formatDateTime(row.last_error_at)}</span>
      )}
    </span>
  )
}

function HealthSection({ health, modelRows, org }: {
  health: ProviderHealthReport
  modelRows: HealthModelRow[]
  org: string
}) {
  const { t } = useTranslation()
  const [providerPage, setProviderPage] = useState(1)
  const [modelPage, setModelPage] = useState(1)
  if (health.providers.length === 0) {
    return (
      <section className="space-y-2" data-testid="routing-health">
        <h2 className="text-base font-semibold">{t('routingMap.healthTitle')}</h2>
        <StateNotice state="empty" message={t('routingMap.emptyHealth')} />
      </section>
    )
  }
  const providerColumns: DataTableColumn<ProviderHealth>[] = [
    { key: 'provider', header: t('routingMap.colProvider'), type: 'text', mono: true },
    { key: 'requests', header: t('routingMap.colRequests'), format: 'number', align: 'right' },
    { key: 'errors', header: t('routingMap.colErrors'), format: 'number', align: 'right' },
    { key: 'error_rate', header: t('routingMap.colErrorRate'), format: 'percent', align: 'right' },
    {
      key: 'models', header: t('routingMap.colTraffic'), sortable: false,
      render: p => <TrafficSpark models={p.models} />,
    },
  ]
  const modelColumns: DataTableColumn<HealthModelRow>[] = [
    { key: 'provider', header: t('routingMap.colProvider'), type: 'text', mono: true },
    { key: 'model', header: t('routingMap.colModel'), type: 'text', mono: true },
    { key: 'requests', header: t('routingMap.colRequests'), format: 'number', align: 'right' },
    { key: 'errors', header: t('routingMap.colErrors'), format: 'number', align: 'right' },
    { key: 'error_rate', header: t('routingMap.colErrorRate'), format: 'percent', align: 'right' },
    { key: 'p50_ms', header: t('routingMap.colP50'), format: 'duration', unit: 'ms', align: 'right' },
    { key: 'p95_ms', header: t('routingMap.colP95'), format: 'duration', unit: 'ms', align: 'right' },
    { key: 'last_error', header: t('routingMap.colLastError'), sortable: false, render: r => <LastErrorCell row={r} /> },
  ]
  return (
    <section className="space-y-4" data-testid="routing-health">
      <h2 className="text-base font-semibold">{t('routingMap.healthTitle')}</h2>
      <DataTable
        columns={providerColumns}
        rows={health.providers}
        getRowId={p => p.provider}
        page={providerPage}
        pageSize={50}
        onPageChange={setProviderPage}
        caption={t('routingMap.healthTitle')}
      />
      <DataTable
        columns={modelColumns}
        rows={modelRows}
        getRowId={r => `${r.provider}:${r.model}`}
        page={modelPage}
        pageSize={50}
        onPageChange={setModelPage}
        caption={`${t('routingMap.healthTitle')} · ${t('routingMap.colModel')}`}
        renderActions={r => <RequestsLink filter={{ model: r.model }} org={org} />}
      />
    </section>
  )
}

/** Copy for a failed map load, branched on the HTTP status the API contract defines. */
function mapFailCopy(status: number | undefined, t: T): string {
  if (status === 401 || status === 403) return t('routingMap.mapSessionRequired')
  if (status === 404) return t('routingMap.mapNoAccess')
  return t('routingMap.mapFailed')
}

/**
 * The failed-map notice: what the API contract actually means by the status
 * (session/permission; the API answers 404 for a foreign org AND for a
 * member without routing permission — indistinguishable by design, so the
 * copy says both), plus the one useful next action: retry.
 */
function MapStateNotices({ failure, onRetry }: { failure: ReadFailure | null; onRetry: () => void }) {
  const { t } = useTranslation()
  return (
    <StateNotice
      state="error"
      message={mapFailCopy(failure?.status, t)}
      action={{ label: t('common.retry'), onClick: onRetry }}
    />
  )
}

/**
 * The partial input, named: targets that chains/aliases/rules point at but
 * that have no registry row. The graph shows them as dashed phantoms; this
 * notice says the same fact in words (code font, not a fake table).
 */
function MissingTargetsNotice({ names }: { names: string[] }) {
  const { t } = useTranslation()
  if (names.length === 0) return null
  return (
    <StateNotice
      state="partial"
      message={t('routingMap.mapPartial')}
      details={
        <span style={{ fontFamily: 'var(--astra-font-code)' }}>
          {names.join(' · ')}
        </span>
      }
    />
  )
}

/**
 * Map-scope status notices, extracted so the page body stays flat: failed
 * copy (status-branched) or the loading/stale distinction — a same-org
 * refresh with no data yet is "loading", a refresh over still-renderable
 * data is "stale" and keeps the graph visible below. Another org's map is
 * never the "previous" one: its read starts empty.
 */
function MapStatusBlock({ read, onRetry }: { read: ScopedRead<RoutingMap>; onRetry: () => void }) {
  const { t } = useTranslation()
  if (read.phase === 'failed') return <MapStateNotices failure={read.failure} onRetry={onRetry} />
  if (read.phase === 'loading') {
    return read.data === null
      ? <StateNotice state="loading" />
      : <StateNotice state="stale" message={t('routingMap.mapStale')} />
  }
  return null
}

// ===== Recorded request paths (/routing/actual) =====

/**
 * The pending or failed notice of one scoped read. The copy branches on the
 * status the API contract defines: 401 no session; 404 a foreign org or a
 * member without the permission (deliberately indistinguishable); anything
 * else — network, timeout, a wrong shape, another org's echo, a defensive
 * 403 — a plain failure. The one useful next action is retry.
 */
function ReadStatus({ read, failCopy, onRetry }: {
  read: ScopedRead<unknown>
  failCopy: (status: number | undefined) => string
  onRetry: () => void
}) {
  const { t } = useTranslation()
  if (read.phase === 'failed') {
    return (
      <StateNotice
        state="error"
        message={failCopy(read.failure?.status)}
        action={{ label: t('common.retry'), onClick: onRetry }}
      />
    )
  }
  if (read.phase === 'loading') return <StateNotice state="loading" />
  return null
}

function actualFailCopy(status: number | undefined, t: T): string {
  if (status === 401 || status === 403) return t('routingMap.actualSessionRequired')
  if (status === 404) return t('routingMap.actualNoAccess')
  return t('routingMap.actualFailed')
}

/** The recorded paths of one lookback window; no second period control. */
function ActualPanel({ org, lookback, scope }: { org: string; lookback: string; scope: ScopeWindow }) {
  const { t } = useTranslation()
  const actual = useScopedRead([org, lookback], signal => getRoutingActual(org, lookback, { signal }))
  return (
    <section className="space-y-2" data-testid="routing-actual">
      <h2 className="text-base font-semibold">{t('routingMap.actualTitle')}</h2>
      <p className="text-sm text-[color:var(--astra-text-muted)]" data-testid="routing-actual-hint">{t('routingMap.actualHint')}</p>
      <ReadStatus read={actual.view} failCopy={status => actualFailCopy(status, t)} onRetry={actual.retry} />
      {actual.view.phase === 'ready' && actual.view.data && <ActualTable report={actual.view.data} scope={scope} org={org} />}
    </section>
  )
}

/** The server-reported window, rather than the selected bounds. */
function WindowStatement({ covered }: { covered: RecordedWindow }) {
  const { t } = useTranslation()
  const bounds = { from: formatDateTime(covered.from), to: formatDateTime(covered.to) }
  const text = covered.kind === 'custom-not-applied'
    ? t('routingMap.actualWindowCustom', {
        ...bounds,
        customFrom: formatDateTime(covered.customFrom),
        customTo: formatDateTime(covered.customTo),
      })
    : t('routingMap.actualWindowRolling', bounds)
  return <p className="text-sm text-[color:var(--astra-text-muted)]" data-testid="routing-actual-window">{text}</p>
}

/** A recorded used model, or the explicit not-recorded mark when the log has none. */
function UsedModelCell({ used }: { used: string }) {
  if (used.trim() !== '') return <>{used}</>
  return <NotRecorded />
}

/**
 * The recorded-paths table. Every number is the API's own: counts, the
 * share column (a fraction of attributed traffic, formatted as a percent),
 * and the coverage sentence — the UI never re-derives shares or totals.
 * An edge without a recorded used model keeps its row but offers no drill-down.
 */
function ActualTable({ report, scope, org }: { report: RoutingActualReport; scope: ScopeWindow; org: string }) {
  const { t } = useTranslation()
  const [page, setPage] = useState(1)
  const covered = recordedWindow(scope, report)
  const columns: DataTableColumn<RoutingActualEdge>[] = [
    { key: 'from', header: t('routingMap.colRequested'), type: 'text', mono: true },
    { key: 'to', header: t('routingMap.colUsed'), type: 'text', mono: true, render: e => <UsedModelCell used={e.to} /> },
    { key: 'requests', header: t('routingMap.colRequests'), format: 'number', align: 'right' },
    { key: 'share', header: t('routingMap.colShare'), format: 'percent', align: 'right' },
  ]
  return (
    <>
      <WindowStatement covered={covered} />
      <DataTable
        columns={columns}
        rows={report.edges}
        getRowId={edgeRowId}
        page={page}
        pageSize={50}
        onPageChange={setPage}
        caption={t('routingMap.actualTitle')}
        empty={t('routingMap.emptyActual')}
        renderActions={e => <RequestsLink filter={edgeDrillParams(e, covered)} org={org} />}
      />
      <p className="text-sm text-[color:var(--astra-text-muted)]" data-testid="routing-actual-coverage">
        {t('routingMap.actualCoverage', {
          attributed: formatNumber(report.coverage.attributed_requests),
          total: formatNumber(report.coverage.total_requests),
          unattributed: formatNumber(report.coverage.unattributed_requests),
          share: formatPercentRatio(report.coverage.share, uiLocale()),
        })}
      </p>
    </>
  )
}

// ===== Routing snapshot (/routing/snapshot) =====

/** The 404 line names the routing permission: the snapshot is gated by routing.manage, like the map. */
function snapshotFailCopy(status: number | undefined, t: T): string {
  if (status === 401 || status === 403) return t('routingMap.snapshotSessionRequired')
  if (status === 404) return t('routingMap.snapshotNoAccess')
  return t('routingMap.snapshotFailed')
}

/**
 * The overrides that were enabled when the snapshot was captured — a
 * point-in-time read, not an evaluation of any request. Only the embedded
 * map and the overrides are mutually consistent (one store read); the map
 * sections above come from a separate read and may already differ. The
 * embedded map is not rendered — it stays typed for a what-if simulation
 * that needs the consistent copy.
 */
function SnapshotPanel({ org }: { org: string }) {
  const { t } = useTranslation()
  const snapshot = useScopedRead([org], signal => getRoutingSnapshot(org, { signal }))
  return (
    <section className="space-y-2" data-testid="routing-snapshot">
      <h2 className="text-base font-semibold">{t('routingMap.snapshotTitle')}</h2>
      <p className="text-sm text-[color:var(--astra-text-muted)]" data-testid="routing-snapshot-hint">{t('routingMap.snapshotHint')}</p>
      <ReadStatus read={snapshot.view} failCopy={status => snapshotFailCopy(status, t)} onRetry={snapshot.retry} />
      {snapshot.view.phase === 'ready' && snapshot.view.data && <SnapshotTable snap={snapshot.view.data} org={org} />}
    </section>
  )
}

/** The overrides enabled at capture time, in evaluation order (the API already sorted them). */
function SnapshotTable({ snap, org }: { snap: RoutingSnapshotReport; org: string }) {
  const { t } = useTranslation()
  const [page, setPage] = useState(1)
  const columns: DataTableColumn<RoutingActiveOverride>[] = [
    { key: 'match_expr', header: t('routingMap.colRule'), type: 'text', mono: true },
    { key: 'priority', header: t('routingMap.colPriority'), type: 'number', align: 'right' },
    { key: 'target_model', header: t('routingMap.colTarget'), type: 'text', mono: true },
  ]
  return (
    <>
      <p className="text-sm text-[color:var(--astra-text-muted)]" data-testid="routing-snapshot-captured">
        {t('routingMap.snapshotCaptured', { time: formatDateTime(snap.captured_at) })}
      </p>
      <DataTable
        columns={columns}
        rows={snap.active_overrides}
        getRowId={o => o.id}
        page={page}
        pageSize={50}
        onPageChange={setPage}
        caption={t('routingMap.snapshotTitle')}
        empty={t('routingMap.emptySnapshot')}
        renderActions={o => <RequestsLink filter={{ model: o.target_model }} org={org} />}
      />
    </>
  )
}
