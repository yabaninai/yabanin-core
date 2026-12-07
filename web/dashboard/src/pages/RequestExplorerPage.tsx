import { useEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { useHashParam, useHashParamValues } from '../hooks/useHashParam'
import { useInspectParam } from '../hooks/useInspectParam'
import { usePermissions } from '../hooks/usePermissions'
import { RequestExchange } from './RequestExchange'
import { CorrelationDecisions } from './CorrelationDecisions'
import { requestBodyText } from './requestBodyText'
import { detailFailure, selectedDrawerDetail, type DetailFailure } from './requestInspectorSelection'
import { answerStatusText } from './answerStatusText'
import { useRequestLabelKeys } from '../hooks/useRequestLabelKeys'
import {
  getRequestDetail, isRequestListStats, listRequests, requestStats, fetchSavingsReport,
  type RequestDetail, type RequestListStats, type RequestRow,
} from '../api/client'
import { currentHashQuery, INSPECT_ROW_PARAM, relatedListHref, selectedRequestRowId } from '../lib/inspectUrl'
import {
  appendClause, parseYQL, serializeYQL, YQL_FIELDS, type YqlFieldMeta,
} from '../lib/queryLang'
import type { SortState } from '../lib/tableSort'
import { formatMoneyCell } from '../lib/columnFormat'
import { tablePrefsKey } from '../lib/tablePrefs'
import { PageHeader } from '../components/astra/PageHeader'
import { StateNotice } from '../components/astra/StateNotice'
import { DataTable, type DataTableColumn } from '../components/astra/DataTable'
import { BulkActions, BULK_SELECTION_LIMIT } from '../components/astra/BulkActions'
import { RowActions } from '../components/astra/RowActions'
import { TableSettingsMenu } from '../components/astra/TableSettingsMenu'
import { downloadCSV, toCSV } from '../components/astra/csv'
import { RequestInspector } from '../components/astra/RequestInspector'
import { MetricStrip, type Metric, type MetricState } from '../components/astra/MetricStrip'
import { FilterBar, type FilterBarHandle } from '../components/astra/FilterBar'
import { GlobalScopeBar } from '../components/GlobalScopeBar'
import { Pagination } from '../components/Pagination'
import { useGlobalScope } from '../lib/globalScope'
import { resolveRequestFilters } from './requestExplorerWindow'
import { useAutoRefresh, useAutoRefreshInterval, useDocumentHidden } from '../lib/freshness'
import { FreshnessControl } from '../components/astra/FreshnessControl'
import { useTablePrefs } from '../hooks/useTablePrefs'
import { buildRequestJourney, decisionText, type StoredDecision } from '../lib/requestJourney'
import { modelChanged } from './requestModelComparison'

// The request explorer's data surfaces:
//   - GET /api/organizations/{id}/requests — one YQL filter system (quick
//     fields and the errors-only toggle compile into the committed query),
//     honest pagination (server total);
//   - the inspector is the right-side drawer, deep-linkable via
//     ?inspect=request:<id>; a row click opens it;
//   - GET /api/analytics/savings — model value hints for the quick filter.
// Privacy mode masks error text and hides raw JSON.

const PRIVACY_KEY = 'explorer-privacy-mode'
// One «⋯» RowActions toggle per row — the page size keeps
// the whole page (rows + chrome) within the ≤40-button budget.
const PAGE_SIZE = 25
const TABLE_ID = 'requests-explorer'

// Compact rows and a short default column set — the
// identity/error/tool columns move to the table settings menu.
const DEFAULT_HIDDEN_COLUMNS = ['request_id', 'tool_calls', 'error']

// The explorer sorts SERVER-side — a header click rewrites the
// `order by` clause of the committed YQL query (the single sort source of
// truth, already URL-persisted via the `query` param) and the refetch applies
// it. Columns without an orderable YQL counterpart (composite/label columns)
// are not sortable. Sorting never reorders rows locally: rows arrive in the
// server order for the requested page.
const SORT_YQL_FIELD: Record<string, string> = {
  request_id: 'request',
  created_at: 'created',
  model_used: 'model',
  status_code: 'status',
  cost_usd: 'cost',
  ttft: 'ttft',
  task_id: 'task',
  error: 'error',
}
const SORT_COLUMN_KEY: Record<string, string> = Object.fromEntries(
  Object.entries(SORT_YQL_FIELD).map(([column, field]) => [field, column]),
)

function toRFC3339(local: string): string {
  // datetime-local -> RFC3339 (UTC assumed; the inputs are labeled UTC).
  return local ? `${local}:00Z` : ''
}

/** ISO Z timestamp -> datetime-local value (UTC inputs, minute precision). */
function toLocalInput(iso: string): string {
  return iso ? iso.slice(0, 16) : ''
}

// Request-log detail fields for the inspector. The stored response
// snapshot (redacted/truncated at storage) is shown as raw JSON; the request
// body is NOT stored and is stated as such, never invented. Privacy mode hides
// the raw snapshot and the error text.

// CV-02: the one-request journey renders from the pure view model
// (../lib/requestJourney.ts) so every displayed fact reconciles with a
// stored request_logs column. Stages: request → routing decision → upstream
// serving → response outcome. Absence stays explicit at each stage:
//   - legacy rows without routing_decision state that (never a blank skip);
//   - a pre-upstream termination (budget 429 projection: model_used='')
//     renders "no upstream attempt" and NO attempt/retry/TTFT facts;
//   - null counters (legacy rows) render "not recorded", never 0/1;
//   - the per-attempt note states why no attempt list exists (field-matrix
//     G2: producers record summary counters only). Config is never shown
//     here — only what this row actually recorded.

// CORE-TRACE-04: when the parsed decision carries the matched routing
// rule's identity ref, a mono chip appends the short rule id + content
// version; the tooltip holds the full id. Two same-name rules stay
// distinguishable in request history, and rows logged before that rule's
// edit keep showing the ORIGINAL version (the ref was frozen into the
// stored payload at match time). Absent ref → no chip (never a fabricated
// identity). The compact decision text itself (⚠ reroute marker, class
// @confidence/threshold) comes from the view model's decisionText —
// technical tokens only, language-neutral on purpose.
function ruleChip(d: StoredDecision): React.ReactNode {
  const ruleID = typeof d.rule?.id === 'string' ? d.rule.id : ''
  if (!ruleID) return null
  const short = ruleID.length > 8 ? ruleID.slice(0, 8) : ruleID
  const version = typeof d.rule?.version === 'string' && d.rule.version ? ` · v${d.rule.version}` : ''
  return (
    <span
      title={`rule ${ruleID}${version}`}
      className="rounded border border-[color:var(--astra-rule-strong)] px-1 text-xs text-[color:var(--astra-text-muted)]"
      style={{ fontFamily: 'var(--astra-font-code)' }}
    >
      rule {short}{version}
    </span>
  )
}

// Stage 3 — upstream serving, or the recorded pre-upstream termination.
function journeyUpstreamNode(
  t: (k: string, opts?: Record<string, unknown>) => string,
  j: ReturnType<typeof buildRequestJourney>,
): React.ReactNode {
  if (!j.upstream.reached) {
    // Blocked rows carry no attempt columns (NULL) — nothing attempt-shaped
    // may render here; the outcome lives in stage 4 (status/error).
    return (
      <span className="flex flex-col gap-1" data-testid="journey-blocked">
        <span className="font-medium">{t('explorer.journeyBlockedTitle')}</span>
        <span className="text-xs text-[color:var(--astra-text-muted)]">
          {t('explorer.journeyBlockedDetail', { status: j.response.statusCode })}
        </span>
      </span>
    )
  }
  return (
    <>
      <span style={{ fontFamily: 'var(--astra-font-code)' }}>{j.upstream.modelUsed.value ?? ''}</span>
      <span style={{ fontFamily: 'var(--astra-font-code)' }}>
        {j.response.statusCode}{j.upstream.durationMs ? ` · ${j.upstream.durationMs} ms` : ''}
      </span>
      <span className="text-xs text-[color:var(--astra-text-muted)]">
        {t('explorer.detailAttempts')}: {j.upstream.attemptCount != null ? j.upstream.attemptCount : t('explorer.journeyUnknown')}
        {' · '}{t('explorer.detailRetries')}: {j.upstream.retryCount != null ? j.upstream.retryCount : t('explorer.journeyUnknown')}
        {' · '}{t('explorer.detailTtft')}: {j.upstream.firstTokenMs != null ? j.upstream.firstTokenMs : t('explorer.journeyUnknown')}
      </span>
      <span className="text-xs text-[color:var(--astra-text-muted)]">
        {j.upstream.upstreamUrl.presence === 'recorded'
          ? <span style={{ fontFamily: 'var(--astra-font-code)' }}>{j.upstream.upstreamUrl.value}</span>
          : t('explorer.journeyUpstreamNotRecorded')}
      </span>
    </>
  )
}

// Stage 4 — response outcome. Error absence on a failing status is stated
// ("no error detail recorded"), not glossed as success.
function journeyResponseNode(
  t: (k: string, opts?: Record<string, unknown>) => string,
  j: ReturnType<typeof buildRequestJourney>,
  privacy: boolean,
): React.ReactNode {
  return (
    <>
      <span style={{ fontFamily: 'var(--astra-font-code)' }}>{j.response.statusCode}</span>
      {j.response.error.presence === 'recorded'
        ? <span className="break-all" style={{ fontFamily: 'var(--astra-font-code)' }}>{privacy ? '•••' : j.response.error.value}</span>
        : (j.response.statusCode >= 400
            ? <span className="text-xs text-[color:var(--astra-text-muted)]">{t('explorer.journeyNoErrorDetail')}</span>
            : null)}
      <span className="text-xs text-[color:var(--astra-text-muted)]">
        {t('explorer.detailCache')}: {j.response.cacheHit.presence === 'recorded' ? j.response.cacheHit.value : t('explorer.journeyCacheNone')}
        {' · '}{j.response.tokensIn} → {j.response.tokensOut}
        {' · '}{j.response.answerView.presence === 'recorded'
          ? (j.response.answerView.value === 'complete'
              ? t('explorer.detailAnswerComplete')
              : t('explorer.detailAnswerPartial'))
          : t('explorer.journeyAnswerAbsent')}
        {j.response.finishReason.presence === 'recorded' ? ` · ${j.response.finishReason.value}` : ''}
      </span>
    </>
  )
}

// CV-02: routeTimelineNode now renders the full recorded journey from the
// pure view model — kept under its original name and signature so the
// change stays inside this helper (the page component body is untouched).
function routeTimelineNode(
  t: (k: string, opts?: Record<string, unknown>) => string,
  d: RequestDetail,
  privacy: boolean,
): React.ReactNode {
  const j = buildRequestJourney(d)
  const stageIndex = (n: number) => (
    <span className="inline-flex h-5 w-5 items-center justify-center rounded-full border border-[color:var(--astra-rule-strong)] text-xs text-[color:var(--astra-text-muted)]">{n}</span>
  )
  return (
    <section aria-label={t('explorer.journeyHeading')} className="flex flex-col gap-2">
      <h4 className="text-xs font-medium uppercase tracking-wide text-[color:var(--astra-text-muted)]">{t('explorer.journeyHeading')}</h4>
      <ol className="flex flex-col gap-1 text-sm">
        <li className="flex flex-wrap items-center gap-2" data-testid="journey-request">
          {stageIndex(1)}
          <span className="text-[color:var(--astra-text-muted)]">{t('explorer.journeyStageRequest')}:</span>
          <span style={{ fontFamily: 'var(--astra-font-code)' }}>{j.request.method}</span>
          <span className="text-[color:var(--astra-text-muted)]">→</span>
          {j.request.modelRequested.presence === 'recorded'
            ? <span style={{ fontFamily: 'var(--astra-font-code)' }}>{j.request.modelRequested.value}</span>
            : <span className="text-[color:var(--astra-text-muted)]">{t('explorer.journeyUnknown')}</span>}
        </li>
        <li className="flex flex-wrap items-center gap-2" data-testid="journey-decision">
          {stageIndex(2)}
          <span className="text-[color:var(--astra-text-muted)]">{t('explorer.detailRouting')}:</span>
          {j.decision.parseFailed
            ? <span className="break-all" style={{ fontFamily: 'var(--astra-font-code)' }}>{d.routing_decision}</span>
            : <span className="break-all" style={{ fontFamily: 'var(--astra-font-code)' }}>
                {j.decision.presence === 'recorded' ? decisionText(j.decision) : t('explorer.journeyDecisionNotRecorded')}{' '}
                {ruleChip(j.decision)}
              </span>}
          {j.decision.classifierClass.presence === 'recorded' && (
            <span className="text-xs text-[color:var(--astra-text-muted)]" data-testid="journey-classifier">
              {t('explorer.detailClassifier')}: {j.decision.classifierClass.value}
              {j.decision.classifierConfidence != null ? ` @${j.decision.classifierConfidence.toFixed(2)}` : ''}
              {j.decision.classifierSource.presence === 'recorded' ? ` (${j.decision.classifierSource.value})` : ''}
            </span>
          )}
        </li>
        <li className="flex flex-wrap items-center gap-2" data-testid="journey-upstream">
          {stageIndex(3)}
          <span className="text-[color:var(--astra-text-muted)]">{t('explorer.journeyStageUpstream')}:</span>
          {journeyUpstreamNode(t, j)}
        </li>
        <li className="flex flex-wrap items-center gap-2" data-testid="journey-response">
          {stageIndex(4)}
          <span className="text-[color:var(--astra-text-muted)]">{t('explorer.journeyStageResponse')}:</span>
          {journeyResponseNode(t, j, privacy)}
        </li>
      </ol>
      <p className="text-xs text-[color:var(--astra-text-muted)]">{t('explorer.journeyPerAttemptNote')}</p>
    </section>
  )
}

// Cost provenance from the recorded row (was a hardcoded "not recorded"
// placeholder): usage-based cost with token counts, or the honest
// zero-per-token note for local/subscription routes.
function costProvenanceNode(
  t: (k: string, opts?: Record<string, unknown>) => string,
  d: RequestDetail | null,
): React.ReactNode {
  if (!d) return undefined
  if (!d.cost_in_usd) {
    return <span className="text-[color:var(--astra-text-muted)]">{t('explorer.costZeroRoute')}</span>
  }
  return <span>{t('explorer.costDetail', {
    cost: `$${formatCostUsd(d.cost_in_usd)}`,
    tin: d.tokens_in ?? 0,
    tout: d.tokens_out ?? 0,
  })}</span>
}

function sortedLabelEntries(labels: Record<string, string> | undefined): Array<[string, string]> {
  if (!labels) return []
  return Object.entries(labels).sort(([a], [b]) => a.localeCompare(b))
}

type DetailField = { label: string; value: React.ReactNode; mono?: boolean }
type AddLabel = (key: string, value: string) => void

function buildDetailFields(
  t: ExplorerTranslate,
  d: RequestDetail | null,
  privacy: boolean,
  onAddLabel?: AddLabel,
): DetailField[] {
  if (!d) return []
  return [
    ...metadataFields(t, d, privacy),
    ...labelFields(t, d, onAddLabel),
    ...toolCallFields(t, d, privacy),
    ...answerFields(t, d.response_view, privacy),
    responseField(t, d, privacy),
    ...upstreamFields(t, d, privacy),
  ]
}

function metadataFields(t: ExplorerTranslate, d: RequestDetail, privacy: boolean): DetailField[] {
  const fields: DetailField[] = []
  const add = (label: string, value?: string, mono = true) => {
    if (value) fields.push({ label: t(label), value, mono })
  }
  // The recorded error is a first-class on-call fact; privacy mode masks it
  // (it can carry response/provider detail), like every row surface.
  if (d.error) {
    fields.push({
      label: t('explorer.headerError'),
      value: privacy
        ? <span className="text-[color:var(--astra-text-muted)]">•••</span>
        : <span className="break-all">{d.error}</span>,
      mono: false,
    })
  }
  add('explorer.detailPromptHash', d.prompt_hash)
  add('explorer.detailTier', d.tier_used, false)
  add('explorer.detailClassifier', d.classifier_class, false)
  add('explorer.detailTask', d.task_id)
  add('explorer.detailAgent', d.agent_id)
  return fields
}

function labelFields(t: ExplorerTranslate, d: RequestDetail, onAddLabel?: AddLabel): DetailField[] {
  const labelEntries = sortedLabelEntries(d.labels)
  if (!labelEntries.length) return []
  return [{
    label: t('explorer.labels'),
    mono: false,
    value: (
      <span className="flex flex-col gap-1">
        {labelEntries.map(([key, value]) => (
          <span key={key} className="flex flex-wrap items-center gap-2">
            <button
              type="button"
              onClick={() => onAddLabel?.(key, value)}
              className="inline-flex min-h-[44px] items-center rounded-[length:var(--astra-radius-control)] border border-[color:var(--astra-rule-strong)] px-2 text-start text-xs text-[color:var(--astra-ink)] hover:bg-[color:var(--astra-surface-muted)]"
            >
              <span style={{ fontFamily: 'var(--astra-font-code)' }}>{key}={value}</span>
            </button>
            {key === 'ci.pipeline_url' && value.startsWith('https://') ? <a href={value} className="break-all underline" rel="noreferrer">{value}</a> : null}
          </span>
        ))}
      </span>
    ),
  }]
}

// Prefer recorded per-occurrence calls, then the processed envelope. Only legacy
// rows need arguments recovered from the (possibly truncated) stored sample.
function detailToolCalls(d: RequestDetail): ExtractedToolCall[] {
  if (d.tool_call_invocations?.length) {
    return d.tool_call_invocations.map(inv => ({
      id: inv.call_id ?? undefined,
      name: inv.tool_name,
      arguments: inv.arguments ?? '',
    }))
  }
  if (d.response_view?.tool_calls?.length) {
    return d.response_view.tool_calls.map(tc => ({
      id: tc.id,
      name: tc.name ?? '',
      arguments: tc.arguments ?? '',
    }))
  }
  const recordedNames = (d.tool_calls ?? []).map(tc => tc.tool_name).filter(Boolean)
  const parsedCalls = extractToolCalls(d.upstream_response)
  if (!recordedNames.length) return parsedCalls
  return recordedNames.map(name => {
    const withArgs = parsedCalls.filter(p => p.name === name)
    return {
      id: withArgs.find(p => p.id)?.id,
      name,
      arguments: withArgs.map(p => p.arguments).filter(Boolean).join('\n'),
    }
  })
}

function toolCallFields(t: ExplorerTranslate, d: RequestDetail, privacy: boolean): DetailField[] {
  if (privacy) return []
  const toolCalls = detailToolCalls(d)
  if (toolCalls.length > 0) {
    return [{
      label: t('explorer.detailToolCalls'),
      mono: false,
      value: (
        <ol className="flex flex-col gap-2">
          {toolCalls.map((tc, i) => (
            <li key={tc.id ?? i} className="flex flex-col gap-1">
              <span className="break-all text-xs font-medium text-[color:var(--astra-ink)]">
                {i + 1}. <span style={{ fontFamily: 'var(--astra-font-code)' }}>{tc.name || t('common.unknown')}</span>
                {tc.id ? <span className="text-[color:var(--astra-text-muted)]"> · {tc.id}</span> : null}
              </span>
              <pre className="max-h-40 overflow-auto whitespace-pre-wrap break-all rounded-[length:var(--astra-radius-control)] bg-[color:var(--astra-surface-muted)] p-2 text-xs">{tc.arguments || '—'}</pre>
            </li>
          ))}
        </ol>
      ),
    }]
  }
  if (typeof d.upstream_response === 'string' && d.upstream_response.includes('[truncated]')) {
    return [{
      label: t('explorer.detailToolCalls'),
      mono: false,
      value: <span className="text-[color:var(--astra-text-muted)]">{t('explorer.detailToolCallsTruncated')}</span>,
    }]
  }
  return []
}

function answerFields(t: ExplorerTranslate, rv: RequestDetail['response_view'], privacy: boolean): DetailField[] {
  if (!rv) return []
  return [{
    label: t('explorer.detailAnswer'),
    mono: false,
    value: (
      <div className="flex flex-col gap-2">
        <span className="text-xs text-[color:var(--astra-text-muted)]">{answerStatusText(t, rv)}</span>
        {privacy
          ? <span className="text-[color:var(--astra-text-muted)]">•••</span>
          : <>
              {rv.content ? <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-all rounded-[length:var(--astra-radius-control)] bg-[color:var(--astra-surface-muted)] p-3 text-xs">{rv.content}</pre> : null}
              {rv.reasoning_content ? <details>
                <summary className="cursor-pointer text-xs text-[color:var(--astra-text-muted)]">{t('explorer.detailAnswerReasoning')}</summary>
                <pre className="mt-2 max-h-72 overflow-auto whitespace-pre-wrap break-all rounded-[length:var(--astra-radius-control)] bg-[color:var(--astra-surface-muted)] p-3 text-xs">{rv.reasoning_content}</pre>
              </details> : null}
            </>}
      </div>
    ),
  }]
}

function responseField(t: ExplorerTranslate, d: RequestDetail, privacy: boolean): DetailField {
  const snapshot = requestBodyText(d.response)
  return {
    label: t('explorer.detailResponse'),
    mono: true,
    value: privacy
      ? <span className="text-[color:var(--astra-text-muted)]">•••</span>
      : snapshot !== undefined
        ? <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-all rounded-[length:var(--astra-radius-control)] bg-[color:var(--astra-surface-muted)] p-3 text-xs">{snapshot}</pre>
        : <span className="text-[color:var(--astra-text-muted)]">{t('explorer.detailNoResponse')}</span>,
  }
}

function upstreamFields(t: ExplorerTranslate, d: RequestDetail, privacy: boolean): DetailField[] {
  if (privacy) return []
  const fields: DetailField[] = []
  const sentText = requestBodyText(d.upstream_request)
  if (sentText !== undefined) {
    const changedModel = modelChanged(d.model_requested, d.upstream_request)
    fields.push({
      label: changedModel ? t('explorer.detailSentChanged') : t('explorer.detailSent'),
      mono: true,
      value: <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-all rounded-[length:var(--astra-radius-control)] bg-[color:var(--astra-surface-muted)] p-3 text-xs">{(changedModel ? '⚠ ' : '') + sentText}</pre>,
    })
  }
  const respText = requestBodyText(d.upstream_response)
  if (respText !== undefined) {
    fields.push({
      label: t('explorer.detailModelResponse'),
      mono: true,
      value: <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-all rounded-[length:var(--astra-radius-control)] bg-[color:var(--astra-surface-muted)] p-3 text-xs">{respText}</pre>,
    })
  }
  return fields
}

// The tool/function calls the model requested in this response. Sources:
//   - a non-streaming completion snapshot: choices[].message.tool_calls;
//   - a streamed SSE sample: tool_calls arrive as delta fragments split across
//     chunks — they are aggregated by index (name from the first fragment,
//     arguments concatenated) exactly like OpenAI clients reassemble them.
// A bounded/truncated sample may yield partial arguments; they are shown as
// stored, never fabricated.
interface ExtractedToolCall { id?: string; name: string; arguments: string }

function collectCompletionToolCalls(doc: unknown, out: Map<number, ExtractedToolCall>): void {
  if (!doc || typeof doc !== 'object') return
  const choices = (doc as Record<string, unknown>).choices
  if (!Array.isArray(choices)) return
  for (const ch of choices) {
    if (!ch || typeof ch !== 'object') continue
    const msg = (ch as Record<string, unknown>).message
    const tcs = msg && typeof msg === 'object' ? (msg as Record<string, unknown>).tool_calls : undefined
    if (!Array.isArray(tcs)) continue
    tcs.forEach((tc, i) => {
      if (!tc || typeof tc !== 'object') return
      const r = tc as Record<string, unknown>
      const fn = r.function && typeof r.function === 'object' ? r.function as Record<string, unknown> : {}
      const idx = typeof r.index === 'number' ? r.index : i
      const prev = out.get(idx) ?? { name: '', arguments: '' }
      out.set(idx, {
        id: typeof r.id === 'string' && r.id ? r.id : prev.id,
        name: typeof fn.name === 'string' && fn.name ? fn.name : prev.name,
        arguments: prev.arguments + (typeof fn.arguments === 'string' ? fn.arguments : ''),
      })
    })
  }
}

function collectStreamDeltaToolCalls(line: string, out: Map<number, ExtractedToolCall>): void {
  try {
    const doc = JSON.parse(line)
    if (!doc || typeof doc !== 'object') return
    const choices = (doc as Record<string, unknown>).choices
    if (!Array.isArray(choices)) return
    for (const ch of choices) {
      if (!ch || typeof ch !== 'object') continue
      const delta = (ch as Record<string, unknown>).delta
      const tcs = delta && typeof delta === 'object' ? (delta as Record<string, unknown>).tool_calls : undefined
      if (!Array.isArray(tcs)) continue
      tcs.forEach((tc, i) => {
        if (!tc || typeof tc !== 'object') return
        const r = tc as Record<string, unknown>
        const fn = r.function && typeof r.function === 'object' ? r.function as Record<string, unknown> : {}
        const idx = typeof r.index === 'number' ? r.index : i
        const prev = out.get(idx) ?? { name: '', arguments: '' }
        out.set(idx, {
          id: typeof r.id === 'string' && r.id ? r.id : prev.id,
          name: typeof fn.name === 'string' && fn.name ? fn.name : prev.name,
          arguments: prev.arguments + (typeof fn.arguments === 'string' ? fn.arguments : ''),
        })
      })
    }
  } catch { /* not a JSON frame — skip */ }
}

function extractToolCalls(raw: unknown): ExtractedToolCall[] {
  const out = new Map<number, ExtractedToolCall>()
  if (raw && typeof raw === 'object') {
    collectCompletionToolCalls(raw, out)
    return [...out.entries()].sort((a, b) => a[0] - b[0]).map(([, v]) => v).filter(tc => tc.name || tc.arguments)
  }
  if (typeof raw !== 'string' || !raw) return []
  try {
    collectCompletionToolCalls(JSON.parse(raw), out)
  } catch {
    // Not a single JSON document — a streamed SSE sample: aggregate frames.
    for (const line of raw.split('\n')) {
      const trimmed = line.trim()
      if (!trimmed.startsWith('data: ')) continue
      const payload = trimmed.slice('data: '.length)
      if (payload === '[DONE]') continue
      collectStreamDeltaToolCalls(payload, out)
    }
  }
  return [...out.entries()].sort((a, b) => a[0] - b[0]).map(([, v]) => v).filter(tc => tc.name || tc.arguments)
}

// Per-request costs live in the 1e-5 range: widen precision when the
// 4-decimal view would round a nonzero cost to 0.0000 (reads as "free").
function formatCostUsd(v: number): string {
  return Math.abs(v) >= 0.00005 ? v.toFixed(4) : v.toFixed(6)
}

/** Full-value clipboard copy (the CopyIdButton fallback path). */
async function copyText(value: string): Promise<void> {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(value)
      return
    }
  } catch { /* fall through to the hidden-textarea path */ }
  try {
    const ta = document.createElement('textarea')
    ta.value = value
    ta.style.position = 'fixed'
    ta.style.opacity = '0'
    document.body.appendChild(ta)
    ta.select()
    document.execCommand('copy')
    document.body.removeChild(ta)
  } catch { /* denied — the ID stays visible for manual selection */ }
}

function explorerTableSort(yqlParse: ReturnType<typeof parseYQL>): SortState | null {
  return yqlParse.ok && yqlParse.order && SORT_COLUMN_KEY[yqlParse.order.field]
    ? { key: SORT_COLUMN_KEY[yqlParse.order.field], dir: yqlParse.order.desc ? 'desc' : 'asc' }
    : null
}

type ExplorerTranslate = (key: string, options?: Record<string, unknown>) => string

function storedString(lineage: unknown, fallback?: string) {
  return typeof lineage === 'string' ? lineage : fallback || undefined
}

function inspectorRecord(id: string, loading: boolean, detail: RequestDetail | null, privacy: boolean) {
  if (loading || !id) return null
  return {
    id,
    model: storedString(detail?.model_used),
    regionClaim: storedString(detail?.home_region),
    // Requests predating lineage tracing still have a timestamp in the request log.
    timing: storedString(detail?.created_at),
    raw: privacy ? undefined : detail ?? undefined,
  }
}

function inspectorTimeline(t: ExplorerTranslate, inspectorLoading: boolean, inspectDetail: RequestDetail | null,
  privacy: boolean, failure: DetailFailure | null) {
  return (
    <>
      {!inspectorLoading && !inspectDetail && failure === 'not-found' && (
        <StateNotice state="warning" title={t('explorer.detailRequestUnknownTitle')}
          message={t('explorer.detailRequestUnknown')} />
      )}
      {!inspectorLoading && !inspectDetail && failure === 'failed' && (
        <StateNotice state="error" title={t('explorer.detailRequestFailedTitle')}
          message={t('explorer.detailRequestFailed')} />
      )}
      {inspectDetail ? routeTimelineNode(t, inspectDetail, privacy) : null}
    </>
  )
}

function RequestListStatus({ error, loaded, loading, onRetry }: {
  error: string; loaded: boolean; loading: boolean; onRetry: () => void
}) {
  const { t } = useTranslation()
  return (
    <>
      {error && <StateNotice state="error" message={error} action={{ label: t('common.retry'), onClick: onRetry }} />}
      {!loaded && !loading && (
        <StateNotice state="not-loaded"
          message={t('explorer.notLoaded')} />
      )}
    </>
  )
}

// Offered only once the loaded detail IS the selected row (identity, not
// just selection) to a root operator outside privacy mode; the key remounts
// the control for another row, which discloses what it was showing.
function exchangeFields(t: ExplorerTranslate, detail: RequestDetail | null, privacy: boolean,
  isRoot: boolean | undefined, org: string, id: string, rowKeys: string[]): DetailField[] {
  if (privacy || !isRoot || detail?.request_id !== id || detail.org_id !== org) return []
  return [{
    label: t('explorer.detailBodyNote'),
    value: <RequestExchange key={JSON.stringify([org, id, rowKeys])} org={org} id={id} rowKeys={rowKeys} />,
  }]
}

export function RequestExplorerPage() {
  const { t, i18n } = useTranslation()
  // The org scope is the shared GlobalScope (hash ?org=, remembered
  // across screens) — picked once, it follows the operator; the shared bar
  // below renders its controls. A filtered view
  // is a shareable link and survives reload/back-forward.
  const gs = useGlobalScope()
  const org = gs.org.trim()
  const { isRoot } = usePermissions()
  // links (?model= / ?task= from Models/Tasks screens) are folded into it as
  // clauses once at mount and their params are then dropped from the hash,
  // so a reload can never resurrect a removed chip.
  const [urlModel, setUrlModel] = useHashParam('model')
  const [urlTask, setUrlTask] = useHashParam('task')
  const [urlQuery, setUrlQuery] = useHashParam('query')
  const [yqlCommitted, setYqlCommitted] = useState(() => {
    let q = urlQuery
    if (urlModel.trim()) q = appendClause(q, { kind: 'clause', field: 'model', op: '=', values: [urlModel.trim()] }, null)
    if (urlTask.trim()) q = appendClause(q, { kind: 'clause', field: 'task', op: '=', values: [urlTask.trim()] }, null)
    return q
  })
  const seededLegacyParams = urlModel.trim() !== '' || urlTask.trim() !== ''
  useEffect(() => {
    if (!seededLegacyParams) return
    setUrlModel('')
    setUrlTask('')
    // One-time legacy-param cleanup after the mount-time fold-in.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])
  const filterBarRef = useRef<FilterBarHandle>(null)
  const yqlParse = useMemo(() => parseYQL(yqlCommitted), [yqlCommitted])

  // The header sort indicator mirrors the order-by clause of the committed
  // query; orderings without a table column (e.g. latency) show as the YQL
  // chip only. Rewriting the committed value re-syncs the FilterBar draft
  // (controlled `applied`) and the URL hash.
  const serverSort = explorerTableSort(yqlParse)
  const applyHeaderSort = (next: SortState | null) => {
    // An invalid committed query cannot be rewritten reliably — the bar's
    // inline parse error explains; fix the query first.
    if (!yqlParse.ok) return
    if (next && !SORT_YQL_FIELD[next.key]) return
    const order = next ? { field: SORT_YQL_FIELD[next.key], desc: next.dir === 'desc' } : null
    const query = serializeYQL(yqlParse.root, order)
    setYqlCommitted(query)
    setUrlQuery(query)
  }
  // The applied window is the GlobalScope period — ONE range field
  // (the preset select in the shared bar). The datetime-local inputs appear
  // only for a hand-pinned custom range and mirror the shared scope.
  const [fromLocal, setFromLocal] = useState(() => toLocalInput(gs.from))
  const [toLocal, setToLocal] = useState(() => toLocalInput(gs.to))
  useEffect(() => {
    setFromLocal(toLocalInput(gs.from))
    setToLocal(toLocalInput(gs.to))
  }, [gs.from, gs.to])
  const commitWindow = (from: string, to: string) => {
    setFromLocal(from)
    setToLocal(to)
    if (from && to) gs.setRange(toRFC3339(from), toRFC3339(to))
  }
  const [privacy, setPrivacy] = useState<boolean>(() => {
    try { return localStorage.getItem(PRIVACY_KEY) === '1' } catch { return false }
  })

  const [rows, setRows] = useState<RequestRow[]>([])
  // Bulk selection for the export / add-to-filter actions. Requests
  // are ephemeral (scope + page window), so the selection survives page
  // changes but is dropped whenever the applied scope changes (the debounce
  // effect below) — a stale id must never export or filter silently.
  const [selectedRequestIds, setSelectedRequestIds] = useState<string[]>([])
  const [total, setTotal] = useState(0)
  const [totalPages, setTotalPages] = useState(1)
  const [page, setPage] = useState(1)
  const [requestedPage, setRequestedPage] = useState(1)
  // Aggregate block over the SAME applied filters as the table below. The
  // stats fetch is best-effort: a failure degrades the strip to "Failed to
  // load" and never blocks or fakes the list.
  const [stats, setStats] = useState<RequestListStats | null>(null)
  const [statsFailed, setStatsFailed] = useState(false)

  const [loading, setLoading] = useState(false)
  const [loaded, setLoaded] = useState(false)
  const [loadError, setLoadError] = useState('')
  // Freshness — clock label of the last successful load and the
  // honest stale marker when a REFRESH failed (the shown rows stay).
  const [asOf, setAsOf] = useState<number | null>(null)
  const [refreshStale, setRefreshStale] = useState(false)
  const [autoRefreshMs, setAutoRefreshMs] = useAutoRefreshInterval()
  const tabHidden = useDocumentHidden()
  const [topModels, setTopModels] = useState<Array<{ model: string; actual_cost_usd: number }>>([])
  const { labelKeys, refreshLabels } = useRequestLabelKeys(org)
  const [inspectParam, setInspectParam] = useInspectParam()
  const inspectId = inspectParam.startsWith('request:') ? inspectParam.slice('request:'.length) : inspectParam
  // 0028: which physical row of the (possibly shared) correlation the
  // inspector targets — the list's row_key, kept next to the inspect id so
  // a deep link reproduces the exact row the link author clicked. Absent
  // param = '' like the inspect id; back/forward changes it and refetches.
  // 0028: the row selector must be REACTIVE over its complete ordered value
  // list. A scalar hook reads .get() (first value), so a same-mounted-page
  // hash mutation like row_key=12 -> row_key=12&row_key=99 — or absent ->
  // row_key= — leaves the scalar dependency identical and the previous
  // successful detail stays shown for a URL the server would reject. The
  // values hook re-renders on any list change (absent/blank/duplicates).
  const [inspectRowKeys, setInspectRowKey] = useHashParamValues(INSPECT_ROW_PARAM)
  const [detailResult, setDetailResult] = useState<{
    selection: string; detail: RequestDetail | null; failure: DetailFailure | null
  } | null>(null)
  const inspectSelection = JSON.stringify([org, inspectId, inspectRowKeys])
  const { detail: visibleInspectDetail, loading: inspectorLoading, failure: inspectorFailure } =
    selectedDrawerDetail(inspectSelection, detailResult)
  const gen = useRef(0)
  // Per-table column visibility + density (compact is the
  // default; seeded once for operators without stored prefs).
  const tablePrefs = useTablePrefs(TABLE_ID)
  useEffect(() => {
    try {
      if (localStorage.getItem(tablePrefsKey(TABLE_ID)) !== null) return
    } catch { return }
    tablePrefs.setDensity('compact')
    tablePrefs.setHiddenColumnIds([...DEFAULT_HIDDEN_COLUMNS])
    // One-time first-visit seeding; stored prefs always win afterwards.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [])

  useEffect(() => {
    try { localStorage.setItem(PRIVACY_KEY, privacy ? '1' : '0') } catch { /* non-browser */ }
  }, [privacy])

  // Commit parse-ok drafts (chip removals and builder adds land here too —
  // they rewrite the text). The URL param tracks the committed value, not
  // keystrokes; invalid drafts are held back by the FilterBar and never
  // reach this handler.
  const applyQuery = (next: string) => {
    setYqlCommitted(next)
    setUrlQuery(next)
  }

  // The field registry is a prop — the base YQL registry plus the
  // org's live label keys (GET /api/analytics/label-keys), so the builder can
  // add label.<key> clauses without typing raw syntax.
  const filterFields = useMemo<YqlFieldMeta[]>(() => [
    ...YQL_FIELDS,
    ...labelKeys.map(key => ({ name: `label.${key}`, kind: 'text' as const, nullable: true, orderable: false, aliases: [] })),
  ], [labelKeys])

  // The shared filter params: the list and its aggregate strip must describe
  // exactly the same applied scope (they are fetched together, generation-
  // guarded by `gen`). The quick fields and the errors-only toggle live
  // inside the committed query — there are no parallel filter params.
  const buildFilterParams = () => resolveRequestFilters(gs, yqlCommitted, refreshLabels)

  const load = async (p = 1) => {
    if (!org) return
    const g = ++gen.current
    setLoading(true)
    setLoaded(false)
    setLoadError('')
    setRefreshStale(false)
    setRows([]); setTotal(0); setTotalPages(1); setPage(1); setRequestedPage(p)
    setStats(null); setStatsFailed(false)
    const filterParams = buildFilterParams()
    try {
      const [resp, statsRes] = await Promise.allSettled([
        listRequests({ ...filterParams, page: p, pageSize: PAGE_SIZE }),
        requestStats(filterParams),
      ])
      if (gen.current !== g) return
      if (resp.status === 'fulfilled') {
        setRows(resp.value.data ?? [])
        setTotal(resp.value.pagination?.total ?? resp.value.data?.length ?? 0)
        setTotalPages(resp.value.pagination?.total_pages ?? 1)
        setPage(resp.value.pagination?.page ?? p)
        setAsOf(Date.now())
      } else {
        setLoadError(resp.reason instanceof Error ? resp.reason.message : String(resp.reason))
      }
      // A stats payload that does not parse (empty body, shape drift) is
      // treated exactly like a transport failure: the strip shows the honest
      // "failed to load" state and never crashes on undefined fields.
      if (statsRes.status === 'fulfilled' && isRequestListStats(statsRes.value)) setStats(statsRes.value)
      else setStatsFailed(true)
    } finally {
      if (gen.current === g) { setLoading(false); setLoaded(true) }
    }
  }

  // Refresh (manual ⟳ / auto tick): the SAME applied filters and page,
  // nothing cleared or reset — sorting lives in the committed query, the open
  // inspector (drawer) is untouched, rows are replaced in place on success.
  // A failed refresh keeps the shown rows and sets the honest stale marker
  // (asyncScope: the generation guard discards a superseded completion, and
  // the hook skips ticks while a load is in flight — no parallel requests).
  const refresh = async () => {
    if (!org) return
    const g = ++gen.current
    setLoading(true)
    const p = page || 1
    const filterParams = buildFilterParams()
    try {
      const [resp, statsRes] = await Promise.allSettled([
        listRequests({ ...filterParams, page: p, pageSize: PAGE_SIZE }),
        requestStats(filterParams),
      ])
      if (gen.current !== g) return
      if (resp.status === 'fulfilled') {
        setRows(resp.value.data ?? [])
        setTotal(resp.value.pagination?.total ?? resp.value.data?.length ?? 0)
        setTotalPages(resp.value.pagination?.total_pages ?? 1)
        setPage(resp.value.pagination?.page ?? p)
        setAsOf(Date.now())
        setRefreshStale(false)
        // A SUCCESSFUL refresh is also the recovery path after a
        // failed initial load — the list renders again, the error notice
        // goes, and auto-refresh becomes active with the fresh data.
        setLoadError('')
        setLoaded(true)
      } else {
        setRefreshStale(true)
      }
      if (statsRes.status === 'fulfilled' && isRequestListStats(statsRes.value)) {
        setStats(statsRes.value)
        // An honest recovery: the earlier "failed to load" placeholder goes
        // once the refresh actually brings the numbers back.
        setStatsFailed(false)
      }
      else setStatsFailed(true)
    } finally {
      if (gen.current === g) setLoading(false)
    }
  }

  // Model value hints for the quick field and the query builder (best-effort
  // side fetch; failures just leave the datalist empty).
  useEffect(() => {
    if (!org) return
    fetchSavingsReport({ org_id: org, days: 30 })
      .then(rep => setTopModels((rep.top_models_by_cost ?? []).slice(0, 8)))
      .catch(() => setTopModels([]))
  }, [org])

  // Value suggestions from existing endpoints: models come from the savings
  // report already fetched for the hints.
  const queryValueHints = (field: string): string[] => {
    if (field === 'model' || field === 'model_requested') return topModels.map(m => m.model)
    return []
  }

  // Page change refetch.
  useEffect(() => {
    if (!loaded || requestedPage === 1) return
    void load(requestedPage)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [requestedPage])

  // Auto-search — any filter edit (org, window, YQL query) refetches
  // page 1 after a 400ms debounce. Requires an org (the endpoint is
  // org-scoped); pagination is not part of the debounce (its own effect).
  // The YQL dependency is the COMMITTED value: invalid drafts are held back
  // by the FilterBar and never reach this fetch. The window is the
  // GlobalScope period: picking a preset anywhere moves it.
  useEffect(() => {
    if (!org) return
    setSelectedRequestIds([])
    const timer = setTimeout(() => { void load(1) }, 400)
    return () => clearTimeout(timer)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [org, gs, yqlCommitted])

  // Auto-refresh — the operator's interval (localStorage); paused
  // while the tab is hidden OR the request inspector (drawer) is open; ticks
  // landing on an in-flight load are skipped inside the hook.
  useAutoRefresh({
    intervalMs: autoRefreshMs,
    paused: tabHidden || inspectId !== '',
    active: loaded,
    loading,
    onRefresh: () => { void refresh() },
  })

  // The effect (not a click
  // handler) is what makes the ?inspect=request:<id> deep link work. The
  // detail read forwards the URL's row_key values VERBATIM: one value
  // selects the physical row of a possibly-shared correlation, while a
  // blank or duplicated selector reaches the server's strict 400 (the
  // drawer's honest unknown/failed notice) — the client never collapses
  // duplicates to the first sibling and never silently falls back to the
  // ambiguous correlation read.
  useEffect(() => {
    if (!inspectId) { setDetailResult(null); return }
    let cancelled = false
    setDetailResult(null)
    const rowKeys = inspectRowKeys.length > 0 ? inspectRowKeys : undefined
    const detail = org
      ? getRequestDetail(org, inspectId, undefined, rowKeys)
        .then(rec => ({ detail: rec, failure: null as DetailFailure | null }))
        .catch(error => ({ detail: null, failure: detailFailure(error) }))
      : Promise.resolve({ detail: null, failure: 'failed' as DetailFailure })
    void detail.then(result => {
      if (cancelled) return
      setDetailResult({ selection: inspectSelection, ...result })
    })
    return () => { cancelled = true }
  }, [inspectId, org, inspectRowKeys, inspectSelection])

  // Opens the inspector on one physical row: the correlation id plus, when
  // the row exposes one, its row_key — a click on a shared correlation must
  // not be retargeted to whichever sibling the server happens to pick. The
  // selector is cleared for legacy rows so it can never leak stale into the
  // next inspector.
  const openInspector = (requestId: string, rowKey?: string) => {
    if (!requestId) return
    setInspectRowKey(rowKey ?? '')
    setInspectParam(`request:${requestId}`)
  }
  const closeInspector = () => {
    setInspectParam(null)
    setInspectRowKey('')
    setDetailResult(null)
  }

  const selectedRowId = selectedRequestRowId(inspectId, inspectRowKeys, rows)

  // Chips, the add-filter builder, the YQL input with the error
  // highlight and the cheatsheet live in the shared FilterBar. The page
  // keeps only the committed value, URL sync and refetching.
  const addLabelClause = (key: string, value: string) => {
    filterBarRef.current?.appendClause(
      { kind: 'clause', field: `label.${key}`, op: '=', values: [value] },
    )
  }

  // The requests API is read-only, so the honest bulk actions are
  // the client-side ones — a CSV export of the selected rows and an
  // `request in (…)` filter clause through the shared FilterBar. Privacy
  // mode masks error text in the UI, so the export masks it too.
  const exportSelectedRequestsCsv = (selected: RequestRow[]) => {
    downloadCSV(
      'requests.csv',
      toCSV(
        [t('explorer.headerRequestId'), t('explorer.headerAtUtc'), t('explorer.headerModel'), t('explorer.headerStatus'), t('explorer.headerCostUsd'), t('explorer.headerTokens'), t('explorer.headerTask'), t('explorer.headerError')],
        selected.map(r => [
          r.request_id,
          r.created_at,
          r.model_used,
          r.status_code,
          r.cost_usd,
          `${r.tokens_in}/${r.tokens_out}`,
          r.task_id || '',
          privacy ? '' : (r.error || ''),
        ]),
      ),
    )
  }
  const addSelectedToFilter = (selected: RequestRow[]) => {
    const ids = selected.map(r => r.request_id).filter(Boolean)
    if (ids.length === 0) return
    filterBarRef.current?.appendClause({ kind: 'clause', field: 'request', op: 'in', values: ids })
  }

  // Copy / Inspect / Lineage / label filters live in the per-row «⋯» menu.
  // The toggle keeps its 36px target but is pulled over the cell padding
  // (-my-2) so it does not inflate the compact row height.
  const rowActions = (r: RequestRow) => (
    // The menu's clicks must not also trigger the row's open-drawer click.
    <span className="-my-2 inline-flex items-center" onClick={e => e.stopPropagation()}>
      <RowActions
        label={`${t('common.actions')}: ${r.request_id}`}
        items={[
          { id: 'inspect', label: t('common.inspector'), onSelect: () => openInspector(r.request_id, r.row_key) },
          { id: 'lineage', label: t('explorer.viewLineage'), onSelect: () => { window.location.hash = `#lineage?req=${encodeURIComponent(r.request_id)}` } },
          { id: 'copy', label: t('common.copy'), onSelect: () => { void copyText(r.request_id) } },
          ...sortedLabelEntries(r.labels).slice(0, 3).map(([key, value]) => ({
            id: `label-${key}`,
            label: `label.${key} = ${value}`,
            onSelect: () => addLabelClause(key, value),
          })),
        ]}
      />
    </span>
  )

  const columns: DataTableColumn<RequestRow>[] = [
    { key: 'created_at', header: t('explorer.headerAtUtc'), format: 'date', render: r => <span style={{ fontFamily: 'var(--astra-font-code)' }}>{r.created_at.slice(0, 19).replace('T', ' ')}</span> },
    { key: 'model_used', header: t('explorer.headerModel'), type: 'text' },
    { key: 'status_code', header: t('explorer.headerStatus'), align: 'right', mono: true, type: 'number' },
    {
      key: 'cost_usd', header: t('explorer.headerCostUsd'), align: 'right', mono: true, type: 'money', unit: 'USD',
      // Zero cost is "no per-token charge on this route", not "$0.00" —
      // honest em dash; the exact value rides the title hint.
      render: r => {
        if (!(r.cost_usd > 0)) return '—'
        const cell = formatMoneyCell(r.cost_usd, { locale: i18n.language, currency: 'USD' })
        return cell.title != null ? <span title={cell.title}>{cell.text}</span> : cell.text
      },
    },
    {
      // Composite "in/out" display over two server fields — no single order
      // expression, so the header is not a sort control (the tooltip explains).
      key: 'tokens', header: t('explorer.headerTokens'), align: 'right', mono: true, sortable: false,
      render: r => `${r.tokens_in}/${r.tokens_out}`,
    },
    {
      // Observability parity (Bifrost attempt trail). Absent = unknown
      // (legacy row or non-streaming) — rendered as an em dash, never 0,
      // and sorted as missing (last), never as -1/0.
      key: 'ttft', header: t('explorer.headerTtft'), align: 'right', mono: true, type: 'number', unit: 'ms',
      getSortValue: r => r.first_token_ms ?? null,
      render: r => r.first_token_ms != null ? String(r.first_token_ms) : '—',
    },
    { key: 'task_id', header: t('explorer.headerTask'), type: 'text', render: r => r.task_id || '—' },
    {
      // Labels are not orderable server-side (YQL: "cannot order by label").
      // Scanning-only here: filtering by a label lives in the row menu and
      // the drawer (one interaction per row).
      key: 'labels', header: t('explorer.labels'), sortable: false,
      render: r => {
        const entries = sortedLabelEntries(r.labels)
        if (entries.length === 0) return '—'
        const shown = entries.slice(0, 3)
        const rest = entries.length - shown.length
        return (
          <span className="flex flex-wrap items-center gap-1">
            {shown.map(([key, value]) => (
              <span
                key={key}
                className="inline-flex max-w-full items-center rounded-[length:var(--astra-radius-control)] border border-[color:var(--astra-rule-strong)] px-2 py-0.5 text-xs text-[color:var(--astra-ink)]"
              >
                <span className="break-all" style={{ fontFamily: 'var(--astra-font-code)' }}>{key}={value}</span>
              </span>
            ))}
            {rest > 0 ? <span className="text-xs text-[color:var(--astra-text-muted)]">{t('explorer.labelMore', { count: rest })}</span> : null}
          </span>
        )
      },
    },
    {
      // fields the list API already carries: a cache hit, a fallback (more
      // than one attempt), intra-model retries. Absent facts are an em
      // dash — never a fake "clean".
      key: 'decision', header: t('explorer.detailRouting'), sortable: false,
      headerHint: t('explorer.detailRouting'),
      render: r => {
        const parts: React.ReactNode[] = []
        if (r.cache_hit_type && r.cache_hit_type !== 'miss') {
          parts.push(<span key="cache" title={t('explorer.detailCache')}>{r.cache_hit_type}</span>)
        }
        if (r.attempt_count != null && r.attempt_count > 1) {
          parts.push(<span key="attempts" title={t('explorer.detailAttempts')}>×{r.attempt_count}</span>)
        }
        if (r.retry_count != null && r.retry_count > 0) {
          parts.push(<span key="retries" title={t('explorer.detailRetries')}>↻{r.retry_count}</span>)
        }
        if (parts.length === 0) return '—'
        return <span className="flex flex-wrap items-center justify-end gap-2">{parts}</span>
      },
    },
    {
      // Tool/function calls of THIS request (list surface): distinct
      // recorded names, straight from the org-scoped tool_calls table.
      // The drawer keeps the deep view (ids, arguments, sample parse).
      // Privacy mode masks names — they are response content. The tool
      // field is not orderable server-side.
      key: 'tool_calls', header: t('explorer.headerToolCalls'), sortable: false,
      render: r => privacy
        ? <span className="text-[color:var(--astra-text-muted)]">•••</span>
        : r.tool_calls?.length
          ? <span className="break-all text-xs" style={{ fontFamily: 'var(--astra-font-code)' }}>{r.tool_calls.join(', ')}</span>
          : '—',
    },
    {
      key: 'error', header: t('explorer.headerError'), type: 'text',
      render: r => privacy
        ? <span className="text-[color:var(--astra-text-muted)]">•••</span>
        : <span className="break-all text-xs">{r.error || '—'}</span>,
    },
    {
      key: 'request_id', header: t('explorer.headerRequestId'), mono: true, type: 'text',
      render: r => <span className="break-all">{r.request_id || '—'}</span>,
    },
  ]

  // Aggregate strip over the applied scope. Three honest states: loading
  // (calm ellipsis), failed (explicit "failed to load", table unaffected),
  // measured values. Unknown/zero-latency rows are excluded server-side, so
  // the latency numbers never include fake zeros.
  const statsMetrics: Metric[] = (() => {
    const allLabels = ['statRequests', 'statSuccessRate', 'statAvgLatency', 'statP95Latency']
    if (statsFailed) {
      return allLabels.map(label => ({
        label: t(`explorer.${label}`),
        value: t('states.failedToLoad'),
        state: 'unknown' as MetricState,
      }))
    }
    if (!stats) {
      return allLabels.map(label => ({
        label: t(`explorer.${label}`),
        value: '',
        state: 'loading' as MetricState,
      }))
    }
    return [
      { label: t('explorer.statRequests'), value: stats.total_requests.toLocaleString(), source: t('explorer.statsSource'), state: 'ok' as MetricState },
      { label: t('explorer.statSuccessRate'), value: `${(stats.success_rate * 100).toFixed(1)}%`, unit: t('explorer.statSuccessOfTotal'), state: 'ok' as MetricState },
      { label: t('explorer.statAvgLatency'), value: Math.round(stats.average_latency_ms).toLocaleString(), unit: 'ms', state: 'ok' as MetricState },
      { label: t('explorer.statP95Latency'), value: Math.round(stats.p95_latency_ms).toLocaleString(), unit: 'ms', state: 'ok' as MetricState },
    ]
  })()

  // The decisions link and preview use correlation identity, not physical row identity.
  const decisionsLink = relatedListHref('policy-decisions', currentHashQuery(), { org, request: inspectId })

  return (
    // Density budget: ≥15 rows at 1440×900. One compact band carries the
    // applied scope AND the table settings; the aggregate strip sits under
    // the table so the rows start as high as possible.
    <div className="flex flex-col gap-3">
      <PageHeader
        title={t('explorer.title')}
        freshness={
          <FreshnessControl
            asOf={asOf}
            stale={refreshStale}
            loading={loading}
            // The requests endpoint is org-scoped: without an org there is
            // nothing to refresh.
            disabled={!org}
            onRefresh={() => { void refresh() }}
            intervalMs={autoRefreshMs}
            onIntervalChange={setAutoRefreshMs}
          />
        }
      />
      {privacy && (
        <StateNotice state="partial" title={t('explorer.privacyOnTitle')}
          message={t('explorer.privacyOnMessage')} />
      )}

      {/* The applied scope: org · period from the shared GlobalScope.
          ONE range field — the preset; the two borders appear only for a
          hand-pinned custom range. The privacy toggle carries its hint as a
          native tooltip (what masking covers) plus the banner above. */}
      <div className="flex flex-wrap items-end justify-between gap-x-4 gap-y-2 rounded-[length:var(--astra-radius-panel)] border border-[color:var(--astra-rule)] bg-[color:var(--astra-surface)] px-4 py-1.5">
        <div className="flex flex-wrap items-end gap-x-4 gap-y-2">
          <GlobalScopeBar fields={['org', 'period']} orgLabel={t('explorer.organizationId')} />
          {gs.period === 'custom' && (
            <>
              <label className="flex flex-col gap-1 text-sm">
                <span className="text-[color:var(--astra-text-muted)]">{t('explorer.fromUtc')}</span>
                <input type="datetime-local" value={fromLocal} onChange={e => commitWindow(e.target.value, toLocal)}
                  className="min-h-[44px] rounded-[length:var(--astra-radius-control)] border border-[color:var(--astra-rule-strong)] bg-[color:var(--astra-surface)] px-3 py-2" />
              </label>
              <label className="flex flex-col gap-1 text-sm">
                <span className="text-[color:var(--astra-text-muted)]">{t('explorer.toUtc')}</span>
                <input type="datetime-local" value={toLocal} onChange={e => commitWindow(fromLocal, e.target.value)}
                  className="min-h-[44px] rounded-[length:var(--astra-radius-control)] border border-[color:var(--astra-rule-strong)] bg-[color:var(--astra-surface)] px-3 py-2" />
              </label>
            </>
          )}
          <label title={t('explorer.privacyOnMessage')} className="flex min-h-[44px] items-center gap-2 pb-2 text-sm text-[color:var(--astra-ink)]">
            <input type="checkbox" checked={privacy} onChange={e => setPrivacy(e.target.checked)} />
            {privacy ? t('explorer.privacyOn') : t('explorer.privacyOff')}
          </label>
        </div>
        <TableSettingsMenu
          columns={columns.map(c => ({ key: c.key, header: c.header }))}
          hiddenColumnIds={tablePrefs.hiddenColumnIds}
          onHiddenChange={tablePrefs.setHiddenColumnIds}
          density={tablePrefs.density}
          onDensityChange={tablePrefs.setDensity}
          onReset={tablePrefs.reset}
        />
      </div>

      {/* the ONE filter system — quick fields and the errors-only
          toggle compile into the same committed YQL as the query input and
          the chips (FilterBar hybrid mode). Refetches only parse-ok commits;
          debounceMs=0 keeps commit-on-keystroke, the fetch debounce stays
          below. */}
      <FilterBar
        ref={filterBarRef}
        id="explorer-yql"
        label={t('explorer.queryLabel')}
        mode="hybrid"
        fields={filterFields}
        quickFields={[
          { name: 'model', kind: 'text', nullable: false, orderable: true, aliases: [] },
          { name: 'task', kind: 'text', nullable: true, orderable: true, aliases: [] },
        ]}
        booleanFields={[{
          name: 'errors-only',
          label: t('explorer.errorsOnly'),
          clause: { kind: 'clause', field: 'status', op: '>=', values: ['400'] },
        }]}
        fieldLabels={{ model: t('explorer.model'), task: t('explorer.taskFilter') }}
        applied={yqlCommitted}
        onApply={applyQuery}
        debounceMs={0}
        valueHints={queryValueHints}
      />

      <RequestListStatus error={loadError} loaded={loaded} loading={loading} onRetry={() => void load(1)} />

      {loaded && (
        <section aria-label={t('explorer.requestsHeading')} className="flex flex-col gap-2">
          <BulkActions
            rows={rows}
            getRowId={r => r.row_key || r.request_id || `${r.created_at}-${r.status_code}`}
            getRowLabel={r => r.request_id || r.created_at}
            selectedIds={selectedRequestIds}
            onSelectionChange={setSelectedRequestIds}
            limit={BULK_SELECTION_LIMIT}
            actions={[
              { id: 'requests.bulk.export', label: t('common.exportCsv'), instant: exportSelectedRequestsCsv },
              { id: 'requests.bulk.filter', label: t('bulk.addToFilter'), instant: addSelectedToFilter },
            ]}
          />
          <DataTable
            columns={columns}
            rows={rows}
            getRowId={r => r.row_key || r.request_id || `${r.created_at}-${r.status_code}`}
            selection={{
              selectedRowIds: selectedRequestIds,
              onSelectionChange: setSelectedRequestIds,
              limit: BULK_SELECTION_LIMIT,
              rowLabel: r => r.request_id || r.created_at,
            }}
            page={page}
            pageSize={PAGE_SIZE}
            onPageChange={setRequestedPage}
            pagination="external"
            sortMode="server"
            sort={serverSort}
            onSortChange={applyHeaderSort}
            serverTotal={total}
            scopeNote={t('explorer.scopeNotePage', { page, totalPages })}
            caption={t('explorer.captionRequests')}
            empty={t('explorer.emptyRequests')}
            emptyAction={{ label: t('explorer.clearModelFilter'), onClick: () => applyQuery('') }}
            density={tablePrefs.density}
            hiddenColumnIds={tablePrefs.hiddenColumnIds}
            onRowClick={r => openInspector(r.request_id, r.row_key)}
            selectedId={selectedRowId}
            renderActions={rowActions}
          />
          <Pagination page={page} pageSize={PAGE_SIZE} total={total} totalPages={totalPages} loading={loading} onChange={setRequestedPage} />
          {/* Applied-scope metrics under the table: same filters as the
              list (AUX-20 of the strip contract), kept off the rows'
              vertical budget (v2 item 8). */}
          <MetricStrip aria-label={t('explorer.statsHeading')} metrics={statsMetrics} />
        </section>
      )}

      {inspectId !== '' && (
        <RequestInspector
          variant="drawer"
          loading={inspectorLoading}
          record={inspectorRecord(inspectId, inspectorLoading, visibleInspectDetail, privacy)}
          fields={[
            ...exchangeFields(t, visibleInspectDetail, privacy, isRoot, org, inspectId, inspectRowKeys),
            ...buildDetailFields(t, visibleInspectDetail, privacy, (key, value) => addLabelClause(key, value)),
          ]}
          costProvenance={costProvenanceNode(t, visibleInspectDetail)}
          routeTimeline={inspectorTimeline(t, inspectorLoading, visibleInspectDetail, privacy, inspectorFailure)}
          drawerSupplement={<CorrelationDecisions key={inspectSelection} org={org} requestId={inspectId} decisionsLink={decisionsLink} />}
          links={[
            { label: t('explorer.viewLineage'), href: `#lineage?req=${encodeURIComponent(inspectId)}` },
            { label: t('explorer.decisionsOpenLog'), href: decisionsLink },
          ]}
          onClose={closeInspector}
        />
      )}
    </div>
  )
}
