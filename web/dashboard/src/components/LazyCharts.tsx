import React, { lazy, Suspense } from 'react'

// Reserve chart height while the lazy chunk loads to avoid layout shifts.
export const ChartFallback = () => (
  <div
    aria-hidden="true"
    className="flex min-h-[220px] w-full items-center justify-center rounded border border-dashed border-[color:var(--astra-rule)] text-xs text-[color:var(--astra-text-muted)]"
  >
    …
  </div>
)

const AsyncBarChart = lazy(() => import('./index').then(m => ({ default: m.BarChart })))
const AsyncLineChart = lazy(() => import('./index').then(m => ({ default: m.LineChart })))
const AsyncPieChartSmall = lazy(() => import('./index').then(m => ({ default: m.PieChartSmall })))
const AsyncAnalyticsSeriesChart = lazy(() => import('./index').then(m => ({ default: m.AnalyticsSeriesChart })))

// Type-only re-exports: erased at build time, so the lazy boundary stays the
// only runtime import path for the chart bundle.
export type { AnalyticsSeries, AnalyticsPointClick } from './index'

export const BarChart = (props: React.ComponentProps<typeof AsyncBarChart>) => (
  <Suspense fallback={<ChartFallback />}>
    <AsyncBarChart {...props} />
  </Suspense>
)

export const LineChart = (props: React.ComponentProps<typeof AsyncLineChart>) => (
  <Suspense fallback={<ChartFallback />}>
    <AsyncLineChart {...props} />
  </Suspense>
)

export const AnalyticsSeriesChart = (props: React.ComponentProps<typeof AsyncAnalyticsSeriesChart>) => (
  <Suspense fallback={<ChartFallback />}>
    <AsyncAnalyticsSeriesChart {...props} />
  </Suspense>
)

export const PieChartSmall = (props: React.ComponentProps<typeof AsyncPieChartSmall>) => (
  <Suspense fallback={<ChartFallback />}>
    <AsyncPieChartSmall {...props} />
  </Suspense>
)
