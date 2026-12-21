import { useTranslation } from 'react-i18next'
import { fetchLatencyDistribution, type LatencyDistribution } from '../api/latencyDistribution'
import { AnalyticsSeriesChart } from '../components/LazyCharts'
import { ChartCard } from '../components/astra/ChartCard'
import { MetricStrip, type Metric } from '../components/astra/MetricStrip'
import { StateNotice } from '../components/astra/StateNotice'
import { useScopedRead } from '../hooks/useScopedRead'
import { formatDateTime, formatNumber, uiLocale } from '../i18n/format'
import { formatMs, formatPercentRatio, type Translate } from '../lib/analyticsQuery'
import {
  LATENCY_DISTRIBUTION_MAX_WINDOW_DAYS, latencyDistributionState, latencyHistogramRows, latencyPercentiles,
  latencyWindowTooLarge, type LatencyHistogramRow, type LatencyPercentileView,
} from '../lib/latencyDistribution'
import type { ScopedRead } from '../lib/scopedRead'

// The explorer's "Latency distribution" section. It reads the applied
// organization, window and filter only and renders what the endpoint answers:
// a window the API cannot cover is said in words, a percentile without an
// estimate reads Unknown, and the chart and its table twin share one row set.

export interface LatencyDistributionScope {
  org: string
  from: string
  to: string
  filter: string
  tz: string
}

export function LatencyDistributionSection({ scope }: { scope: LatencyDistributionScope }) {
  const { t } = useTranslation()
  const tooLarge = latencyWindowTooLarge(scope.from, scope.to)
  // An uncovered window disables the read instead of asking for a rejection.
  const readScope = tooLarge ? [] : [scope.org, scope.from, scope.to, scope.filter]
  const read = useScopedRead(
    readScope,
    signal => fetchLatencyDistribution({ orgId: scope.org, from: scope.from, to: scope.to, filter: scope.filter }, { signal }),
  )
  return (
    <section
      aria-labelledby="latency-distribution-title"
      data-testid="latency-distribution"
      className="card flex flex-col gap-3"
    >
      <h2 id="latency-distribution-title" className="text-base font-semibold text-[color:var(--astra-ink)]">
        {t('analytics.latencyDistribution.title')}
      </h2>
      <p className="text-sm text-[color:var(--astra-text-muted)]">{t('analytics.latencyDistribution.purpose')}</p>
      {scope.org !== '' && <LatencyAppliedScope scope={scope} />}
      <LatencyDistributionStatus scope={scope} tooLarge={tooLarge} view={read.view} onRetry={read.retry} />
      <LatencyDistributionBody view={read.view} />
    </section>
  )
}

function LatencyAppliedScope({ scope }: { scope: LatencyDistributionScope }) {
  const { t } = useTranslation()
  const tz = scope.tz || undefined
  return (
    <p className="overflow-wrap-anywhere text-xs text-[color:var(--astra-text-muted)]">
      {t('dashboards.appliedScope', {
        window: `${formatDateTime(scope.from, tz)} – ${formatDateTime(scope.to, tz)}`,
        filter: scope.filter || t('dashboards.noFilter'),
      })}
    </p>
  )
}

function LatencyDistributionStatus({ scope, tooLarge, view, onRetry }: {
  scope: LatencyDistributionScope
  tooLarge: boolean
  view: ScopedRead<LatencyDistribution>
  onRetry: () => void
}) {
  const { t } = useTranslation()
  if (tooLarge) {
    return (
      <StateNotice
        state="warning"
        title={t('analytics.latencyDistribution.windowTooLargeTitle')}
        message={t('analytics.latencyDistribution.windowTooLarge', { days: LATENCY_DISTRIBUTION_MAX_WINDOW_DAYS })}
      />
    )
  }
  if (scope.org === '') return <StateNotice state="not-loaded" message={t('analytics.latencyDistribution.selectOrg')} />
  if (view.phase === 'loading') return <StateNotice state="loading" />
  if (view.phase === 'failed') {
    return (
      <StateNotice
        state="error"
        message={latencyFailureCopy(view.failure?.status, t as Translate)}
        action={{ label: t('common.retry'), onClick: onRetry }}
      />
    )
  }
  return null
}

// The statuses the endpoint's contract defines: 400 a window or filter it
// does not take, 401/403 no session or permission, 503 a store that cannot
// serve the distribution or a read that timed out; anything else is a failure.
function latencyFailureCopy(status: number | undefined, t: Translate): string {
  if (status === 400) return t('analytics.latencyDistribution.rejected', { days: LATENCY_DISTRIBUTION_MAX_WINDOW_DAYS })
  if (status === 401 || status === 403) return t('analytics.latencyDistribution.noAccess')
  if (status === 503) return t('analytics.latencyDistribution.unavailable')
  return t('analytics.latencyDistribution.failed')
}

function LatencyDistributionBody({ view }: { view: ScopedRead<LatencyDistribution> }) {
  const { t } = useTranslation()
  if (view.phase !== 'ready' || view.data === null) return null
  const data = view.data
  const state = latencyDistributionState(data)
  return (
    <>
      {state === 'empty'
        ? (
          <StateNotice
            state="empty"
            title={t('analytics.latencyDistribution.emptyTitle')}
            message={t('analytics.latencyDistribution.emptyMessage')}
          />
        )
        : <LatencyPercentiles data={data} />}
      {state !== 'empty' && <LatencyCoverageNotes data={data} />}
      {state === 'ready' && <LatencyHistogram data={data} />}
    </>
  )
}

function LatencyPercentiles({ data }: { data: LatencyDistribution }) {
  const { t } = useTranslation()
  const locale = uiLocale()
  const metrics: Metric[] = latencyPercentiles(data).map((percentile): Metric => ({
    label: percentile.key,
    unit: 'ms',
    value: percentile.value === null ? t('states.unknown') : formatMs(percentile.value, locale),
    state: percentile.value === null ? 'unknown' : 'ok',
    coverage: percentileCoverage(percentile, data, t as Translate),
    description: t('analytics.latencyDistribution.percentileHint'),
  }))
  metrics.push({
    label: t('analytics.latencyDistribution.measured'),
    value: formatNumber(data.coverage.known_duration_requests),
    coverage: t('analytics.latencyDistribution.ofTotal', { total: formatNumber(data.total_requests) }),
  })
  return (
    <>
      <MetricStrip aria-label={t('analytics.latencyDistribution.percentilesLabel')} metrics={metrics} />
      <p className="text-xs text-[color:var(--astra-text-muted)]">
        {t('analytics.latencyDistribution.caveat', { method: data.percentile_method })}
      </p>
    </>
  )
}

// Where an estimate sits: the closed bucket it was interpolated in, the open
// bucket its rank fell into, or no measured duration at all.
function percentileCoverage(percentile: LatencyPercentileView, data: LatencyDistribution, t: Translate): string {
  const bucket = percentile.bucket
  if (percentile.value !== null && bucket) {
    return t('analytics.latencyDistribution.percentileBucket', {
      lower: formatNumber(bucket.lowerMs),
      upper: formatNumber(bucket.upperMs),
    })
  }
  if (percentile.missing === 'open-bucket') {
    return t('analytics.latencyDistribution.percentileOpenBucket', {
      lower: formatNumber(data.buckets[data.buckets.length - 1].lower_ms),
    })
  }
  return t('analytics.latencyDistribution.percentileNoDuration')
}

function LatencyCoverageNotes({ data }: { data: LatencyDistribution }) {
  const { t } = useTranslation()
  const { sampled, unknown_duration_requests: unknownDuration } = data.coverage
  return (
    <>
      {unknownDuration > 0 && (
        <StateNotice
          state="warning"
          title={t('analytics.latencyDistribution.unknownDuration', { count: unknownDuration })}
          message={t('analytics.latencyDistribution.unknownDurationHint')}
        />
      )}
      <p className="text-xs text-[color:var(--astra-text-muted)]">
        {sampled ? t('analytics.latencyDistribution.sampled') : t('analytics.latencyDistribution.complete')}
      </p>
      <p className="text-xs text-[color:var(--astra-text-muted)]">{t('analytics.latencyDistribution.freshness')}</p>
    </>
  )
}

function LatencyHistogram({ data }: { data: LatencyDistribution }) {
  const { t } = useTranslation()
  const locale = uiLocale()
  const rows = latencyHistogramRows(data, locale)
  return (
    <ChartCard<LatencyHistogramRow>
      title={t('analytics.latencyDistribution.chartTitle')}
      data={rows}
      filename="latency-distribution"
      columns={[
        { key: 'lowerMs', label: t('analytics.latencyDistribution.fromCol'), align: 'right', renderCell: row => formatNumber(row.lowerMs) },
        {
          key: 'upperMs',
          label: t('analytics.latencyDistribution.toCol'),
          align: 'right',
          renderCell: row => (row.upperMs === null ? t('analytics.latencyDistribution.openBucket') : formatNumber(row.upperMs)),
        },
        { key: 'count', label: t('analytics.latencyDistribution.requestsCol'), align: 'right', renderCell: row => formatNumber(row.count) },
        { key: 'share', label: t('analytics.latencyDistribution.shareCol'), align: 'right', format: row => (row.share === null ? '' : formatPercentRatio(row.share, locale)) },
      ]}
    >
      <AnalyticsSeriesChart
        data={rows}
        xKey="tick"
        series={[{ key: 'count', name: t('analytics.latencyDistribution.requestsCol') }]}
        kind="bar"
        valueFormatter={(_seriesKey, value) => formatNumber(value)}
      />
    </ChartCard>
  )
}
