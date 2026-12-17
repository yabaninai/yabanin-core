import { useLayoutEffect, useMemo, useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { EXPR_FIELDS, validateMatchExpr, type ExprIssue } from '../../lib/matchExpr'
import { ApiError } from '../../api/transport'
import {
  createRoutingRule, updateRoutingRule, previewRoutingRule,
  type RoutingRule, type RulePreviewRequest, type RulePreviewResponse, type RulePreviewResult, type RulePreviewSample, type RulePreviewTerm,
} from '../../api/rules'
import { FormDrawer } from '../../components/astra/FormDrawer'
import { ALL_OPS, appendClause, buildClause, isListOp, showsError, visibleIssues } from './helpers'

// One FormDrawer holds the constructor, the raw expression text and the
// server preview, expanded by default. Contract:
//   * the expression language is the gateway's own (pkg/rulesengine) and the
//     client linter only mirrors it; the server preview stays the single
//     arbiter of a verdict;
//   * validation feedback appears only after the operator typed
//     (visibleIssues gate) — an untouched or emptied field is never red;
//     the submit path re-checks and throws, so an invalid draft still
//     cannot be saved (inline error, drawer stays open).

// The selected organization travels in the scope header, never in a sample.
const PREVIEW_SAMPLE_FIELDS = ['model_requested', 'session_id', 'client_ip', 'user_agent'] as const
const DEFAULT_BUILDER_FIELD = 'model_requested'
const DEFAULT_BUILDER_OP = ' starts_with '

export interface RuleDraftPrefill {
  match_expr: string
  target_model: string
  priority?: number
}

export interface RuleFormDrawerProps {
  open: boolean
  /** The rule being edited; null = create. */
  editing: RoutingRule | null
  /** Draft from the quality screen (create mode only). */
  prefill?: RuleDraftPrefill | null
  /** The org the rule belongs to (the committed global scope). */
  orgId: string
  /** Best-effort registry slice for the target autocomplete. */
  models: string[]
  onClose: () => void
  /** Called after a successful create/update (the page reloads the list). */
  onSaved: (created: boolean) => void
  /** Any field edit clears the draft banner's provenance on the page. */
  onFieldEdit?: () => void
}

const EMPTY_SAMPLE: RulePreviewSample = {
  model_requested: '', session_id: '', client_ip: '', user_agent: '',
}

function ExpressionFeedback({ issues }: { issues: ExprIssue[] }) {
  const { t } = useTranslation()
  return <div id="rf-expr-help" role="status" className="mt-1">
    {issues.length === 0 ? (
      <p className="text-[11px] text-[color:var(--astra-text-muted)]">{t('rules.builderEmpty')}</p>
    ) : (
      <ul className="flex flex-col gap-0.5">
        {issues.map(i => (
          <li key={i.message} className="text-[11px]" style={{ color: i.level === 'error' ? 'var(--astra-danger)' : 'var(--astra-warning)' }}>
            <span aria-hidden="true">{i.level === 'error' ? '✕ ' : '△ '}</span>
            {i.message}
          </li>
        ))}
      </ul>
    )}
  </div>
}

type Preview = 'idle' | 'required' | 'checking' | 'stale' | 'invalid' | 'denied' | 'unavailable' | RulePreviewResult

// TraceTerms returns every comparison in source order, even across short circuits.
// Quoted logical operators are data, not boundaries between observations.
function traceClauses(expression: string) {
  const clauses: string[] = []
  let start = 0
  for (const token of expression.matchAll(/"[^"]*"|'[^']*'|&&|\|\|/g)) {
    if (token[0] !== '&&' && token[0] !== '||') continue
    clauses.push(expression.slice(start, token.index).trim())
    start = token.index! + 2
  }
  clauses.push(expression.slice(start).trim())
  return clauses
}

function describesClause(term: RulePreviewTerm, clause: string) {
  const op = ALL_OPS.find(candidate => candidate.trim() === term.operator)
  if (!op) return false
  const index = clause.indexOf(op)
  if (index < 1 || clause.slice(0, index).trim() !== term.field) return false
  const raw = clause.slice(index + op.length).trim()
  const expected = isListOp(op) ? raw : raw.replace(/^(["'])(.*)\1$/, '$2')
  return term.value === expected
}

function validObservations(terms: RulePreviewTerm[], orgId: string, request: RulePreviewRequest) {
  const inputs: Record<string, string> = { ...request.samples[0], org_id: orgId }
  const clauses = traceClauses(request.match_expr)
  return Array.isArray(terms) && terms.length === clauses.length && terms.every((term, i) =>
    typeof term?.matched === 'boolean' && typeof term.field === 'string' &&
    Object.prototype.hasOwnProperty.call(inputs, term.field) && term.actual === inputs[term.field] &&
    describesClause(term, clauses[i])
  )
}

function validRoute(result: RulePreviewResult, summary: RulePreviewResponse['summary'], sample: RulePreviewSample, target: string) {
  if (result?.index !== 0 || typeof result.matched !== 'boolean') return false
  if (summary?.total !== 1 || summary.matched !== Number(result.matched)) return false
  const route = result.matched ? target : sample.model_requested
  return result.requested_model === sample.model_requested && result.effective_model === route
}

function consistentVerdict(expression: string, terms: RulePreviewTerm[], matched: boolean) {
  const operators = [...expression.matchAll(/"[^"]*"|'[^']*'|&&|\|\|/g)]
    .map(token => token[0]).filter(token => token === '&&' || token === '||')
  let conjunction = terms[0].matched
  let disjunction = false
  for (const [index, operator] of operators.entries()) {
    if (operator === '||') {
      disjunction = disjunction || conjunction
      conjunction = terms[index + 1].matched
    } else {
      conjunction = conjunction && terms[index + 1].matched
    }
  }
  return (disjunction || conjunction) === matched
}

function previewResult(response: RulePreviewResponse, orgId: string, request: RulePreviewRequest): Preview {
  if (response?.org_id !== orgId || response.match_expr !== request.match_expr ||
      response.target_model !== request.target_model || response.priority !== request.priority) return 'unavailable'
  if (!Array.isArray(response.results) || response.results.length !== 1) return 'unavailable'
  const [result] = response.results
  const [sample] = request.samples
  if (!validRoute(result, response.summary, sample, request.target_model)) return 'unavailable'
  if (!validObservations(result.terms, orgId, request)) return 'unavailable'
  if (!consistentVerdict(request.match_expr, result.terms, result.matched)) return 'unavailable'
  return result
}

function previewFailure(err: unknown): Preview {
  if (!(err instanceof ApiError)) return 'unavailable'
  if (err.status === 403) return 'denied'
  if (err.status === 400 && err.body) {
    try {
      if (JSON.parse(err.body)?.reason === 'invalid_match_expression') return 'invalid'
    } catch {
      return 'unavailable'
    }
  }
  return 'unavailable'
}

function PreviewVerdict({ preview }: { preview: Preview }) {
  const { t } = useTranslation()
  if (preview === 'idle') return null
  if (preview === 'required') return t('rules.previewTitle')
  if (preview === 'checking') return t('rules.previewRunning')
  if (preview === 'stale') return t('rules.previewStale')
  if (typeof preview === 'string') {
    const labels = {
      invalid: t('rules.previewInvalid'),
      denied: t('rules.previewDenied'),
      unavailable: t('rules.previewUnavailable'),
    }
    return <span style={{ color: 'var(--astra-danger)' }}>{labels[preview]}</span>
  }
  if (!preview.matched) return t('rules.previewNoMatch')
  return <span style={{ color: 'var(--astra-success)' }}>
    {t('rules.previewMatchedTarget', { target: preview.effective_model })}
  </span>
}

function PreviewStatus({ preview }: { preview: Preview }) {
  const statusRef = useRef<HTMLDivElement>(null)
  const readable = preview !== 'idle' && preview !== 'checking'

  // A wrapping verdict and its terms can push the keyboard user's current field out of view.
  useLayoutEffect(() => {
    if (!readable || preview === 'stale') return
    const active = document.activeElement
    if (active?.matches(':focus-visible') && statusRef.current?.closest('form')?.contains(active)) {
      active.scrollIntoView({ block: 'nearest' })
    }
  }, [preview, readable])

  return (
    <div
      ref={statusRef}
      role="status"
      id="rf-preview-status"
      tabIndex={readable ? 0 : -1}
      className="max-h-16 shrink-0 overflow-y-auto [overflow-wrap:anywhere] text-sm font-medium text-[color:var(--astra-text-muted)] empty:sr-only focus-visible:outline focus-visible:outline-[3px] focus-visible:outline-offset-[3px] focus-visible:outline-[color:var(--astra-focus)]"
    >
      <PreviewVerdict preview={preview} />
    </div>
  )
}

function PreviewTerms({ preview }: { preview: Preview }) {
  if (typeof preview === 'string' || !preview.terms.length) return null
  return <ul className="mt-2 flex flex-col gap-0.5 text-xs text-[color:var(--astra-text-muted)]">
    {preview.terms.map((term, i) => <li key={i} className="break-all font-mono">
      <span aria-hidden="true" style={{ color: term.matched ? 'var(--astra-success)' : 'inherit' }}>{term.matched ? '✓' : '✗'}</span>{' '}
      {term.field} {term.operator} {term.value} → {term.actual}
    </li>)}
  </ul>
}

function previewRequestSample(sample: RulePreviewSample): RulePreviewSample {
  return {
    model_requested: sample.model_requested ?? '',
    session_id: sample.session_id ?? '',
    client_ip: sample.client_ip ?? '',
    user_agent: sample.user_agent ?? '',
  }
}

function previewInputs(orgId: string, editing: RoutingRule | null, matchExpr: string, targetModel: string, priority: number) {
  const inScope = orgId !== '' && (!editing || editing.org_id === orgId)
  const draft = { match_expr: matchExpr.trim(), target_model: targetModel.trim(), priority }
  const hasPreviewInputs = inScope && draft.match_expr !== '' && draft.target_model !== ''
  return { draft, inScope, hasPreviewInputs }
}

export function RuleFormDrawer({ open, editing, prefill, orgId, models, onClose, onSaved, onFieldEdit }: RuleFormDrawerProps) {
  const { t } = useTranslation()
  const [matchExpr, setMatchExpr] = useState('')
  const [targetModel, setTargetModel] = useState('')
  const [priority, setPriority] = useState(100)
  const [builderField, setBuilderField] = useState<string>(DEFAULT_BUILDER_FIELD)
  const [builderOp, setBuilderOp] = useState<string>(DEFAULT_BUILDER_OP)
  const [builderValue, setBuilderValue] = useState('')
  const [previewSample, setPreviewSample] = useState<RulePreviewSample>({ ...EMPTY_SAMPLE })
  const [preview, setPreview] = useState<Preview>('idle')
  const previewBusy = preview === 'checking'
  const previewEpoch = useRef(0)
  const checkButton = useRef<HTMLButtonElement>(null)
  const { draft, inScope, hasPreviewInputs } = previewInputs(orgId, editing, matchExpr, targetModel, priority)

  useLayoutEffect(() => {
    // Transient inputs belong to this scope, even when the rule draft stays open.
    setBuilderField(DEFAULT_BUILDER_FIELD)
    setBuilderOp(DEFAULT_BUILDER_OP)
    setBuilderValue('')
    setPreviewSample({ ...EMPTY_SAMPLE })
    setPreview(inScope ? 'idle' : 'denied')
    return () => { previewEpoch.current += 1 }
  }, [open, orgId, editing, inScope])

  // Reset before paint so Check cannot run with the previous drawer's inputs.
  useLayoutEffect(() => {
    if (!open) return
    if (editing) {
      setMatchExpr(editing.match_expr)
      setTargetModel(editing.target_model)
      setPriority(editing.priority)
      return
    }
    setMatchExpr(prefill?.match_expr ?? '')
    setTargetModel(prefill?.target_model ?? '')
    setPriority(prefill?.priority ?? 100)
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, editing])

  // The linter always computes; the UI only SHOWS after input.
  const linterIssues = useMemo(() => validateMatchExpr(matchExpr, t), [matchExpr, t])
  const shown = visibleIssues(matchExpr, linterIssues)
  const blocking = showsError(matchExpr, linterIssues)

  // A stale verdict is worse than none — any edit to the draft or
  // the sample clears the last server answer.
  const resetPreview = () => {
    previewEpoch.current += 1
    if (inScope) setPreview(previous => previous === 'idle' ? 'idle' : 'stale')
  }
  const edit = (apply: () => void) => {
    apply()
    onFieldEdit?.()
    resetPreview()
  }

  const submit = async () => {
    if (!draft.match_expr) throw new Error(t('rules.exprRequired'))
    // Full linter regardless of the display gate: an invalid draft
    // never reaches the API (the server would reject it anyway).
    const all = validateMatchExpr(matchExpr, t)
    if (all.some(i => i.level === 'error')) throw new Error(t('rules.fixErrorsFirst'))
    if (!draft.target_model) throw new Error(t('rules.targetRequired'))
    if (!inScope) throw new Error(t('rules.previewDenied'))
    if (typeof preview === 'string') throw new Error(t('rules.previewTitle'))
    if (editing) {
      await updateRoutingRule(editing.id, draft)
      onSaved(false)
      return
    }
    await createRoutingRule(orgId, draft.match_expr, draft.target_model, draft.priority)
    onSaved(true)
  }

  // The server, not the local linter, distinguishes invalid syntax from a miss.
  const runPreview = async () => {
    if (!hasPreviewInputs || previewBusy) return
    const epoch = ++previewEpoch.current
    setPreview('checking')
    try {
      const request = { ...draft, samples: [previewRequestSample(previewSample)] }
      const resp = await previewRoutingRule(orgId, request)
      if (previewEpoch.current === epoch) setPreview(previewResult(resp, orgId, request))
    } catch (err: unknown) {
      if (previewEpoch.current === epoch) setPreview(previewFailure(err))
    }
  }

  const drawer = (
    <FormDrawer
      open={open}
      kind={t('rules.title')}
      title={editing ? t('rules.editTitle') : t('rules.createTitle')}
      submitLabel={editing ? t('common.save') : t('rules.createRule')}
      onClose={onClose}
      onSubmit={submit}
      actionStatus={<PreviewStatus preview={preview} />}
      actions={
        <button
          ref={checkButton}
          type="button"
          onClick={() => void runPreview()}
          disabled={!hasPreviewInputs}
          aria-disabled={previewBusy || undefined}
          aria-describedby="rf-preview-status"
          className="btn-secondary"
        >
          {previewBusy ? t('rules.previewRunning') : t('rules.previewRun')}
        </button>
      }
    >
      {/* Short evaluation-order explanation: visible, not hidden in
          a details block — this is the one fact operators must know. */}
      <p className="text-xs text-[color:var(--astra-text-muted)]">{t('rules.orderHint')}</p>

      <div>
        <label className="mb-1 block text-xs font-medium text-[color:var(--astra-text-muted)]" htmlFor="rf-expr">
          {t('rules.matchExpression')}
        </label>
        <input
          id="rf-expr"
          value={matchExpr}
          onChange={e => edit(() => setMatchExpr(e.target.value))}
          placeholder={t('rules.matchExprPlaceholder')}
          aria-invalid={blocking || undefined}
          aria-describedby="rf-expr-help"
          className={`control min-w-0 max-w-full font-mono text-xs ${blocking ? 'border-[color:var(--astra-danger)]' : ''}`}
        />
        {/* Neutral guidance while the field is empty — no error. */}
        <ExpressionFeedback issues={shown} />
      </div>

      {/* Constructor: field / operator / value → one grammar-shaped clause. */}
      <div className="flex flex-wrap items-end gap-2 border-t border-[color:var(--astra-rule)] pt-3">
        <label className="flex flex-col gap-1 text-xs">
          <span className="text-[color:var(--astra-text-muted)]">{t('rules.field')}</span>
          <select value={builderField} onChange={e => setBuilderField(e.target.value)} className="control w-auto py-1 font-mono text-xs">
            {EXPR_FIELDS.map(f => <option key={f} value={f}>{f}</option>)}
          </select>
        </label>
        <label className="flex flex-col gap-1 text-xs">
          <span className="text-[color:var(--astra-text-muted)]">{t('rules.operator')}</span>
          <select value={builderOp} onChange={e => setBuilderOp(e.target.value)} className="control w-auto py-1 font-mono text-xs">
            {ALL_OPS.map(op => <option key={op} value={op}>{op.trim()}</option>)}
          </select>
        </label>
        <label className="flex flex-col gap-1 text-xs">
          <span className="text-[color:var(--astra-text-muted)]">{t('rules.value')}</span>
          <input
            value={builderValue}
            onChange={e => setBuilderValue(e.target.value)}
            placeholder={isListOp(builderOp) ? t('rules.valueListPlaceholder') : t('rules.valueSinglePlaceholder')}
            list={builderField === 'model_requested' ? 'rf-model-options' : undefined}
            className="control w-44 py-1 font-mono text-xs"
          />
        </label>
        <button
          type="button"
          onClick={() => edit(() => setMatchExpr(cur => appendClause(cur, buildClause(builderField, builderOp, builderValue))))}
          disabled={!builderValue.trim()}
          className="btn-secondary !px-3 !py-1.5 !text-xs"
        >
          {t('rules.insertClause')}
        </button>
        {matchExpr.trim() !== '' && (
          <button
            type="button"
            onClick={() => edit(() => setMatchExpr(''))}
            className="btn-secondary !px-3 !py-1.5 !text-xs"
          >
            {t('rules.clear')}
          </button>
        )}
      </div>

      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <div>
          <label className="mb-1 block text-xs font-medium text-[color:var(--astra-text-muted)]" htmlFor="rf-target">
            {t('rules.targetModel')}
          </label>
          <input
            id="rf-target"
            value={targetModel}
            onChange={e => edit(() => setTargetModel(e.target.value))}
            placeholder={t('rules.targetModelPlaceholder')}
            list="rf-model-options"
            className="control w-full font-mono text-xs"
          />
          <datalist id="rf-model-options">
            {models.map(m => <option key={m} value={m} />)}
          </datalist>
        </div>
        <div>
          <label className="mb-1 block text-xs font-medium text-[color:var(--astra-text-muted)]" htmlFor="rf-priority">
            {t('rules.priority')}
          </label>
          <input
            id="rf-priority"
            type="number"
            value={priority}
            onChange={e => edit(() => setPriority(Number(e.target.value)))}
            className="control w-full"
          />
        </div>
      </div>

      <section className="rounded-[length:var(--astra-radius-control)] border border-[color:var(--astra-rule)] p-3" aria-label={t('rules.previewTitle')}>
        <p className="text-xs font-semibold text-[color:var(--astra-ink)]">{t('rules.previewTitle')}</p>
        <p className="mt-1 text-[11px] text-[color:var(--astra-text-muted)]">{t('rules.previewHint')}</p>
        <div className="mt-2 grid grid-cols-1 gap-2 sm:grid-cols-2">
          {PREVIEW_SAMPLE_FIELDS.map(f => (
            <label key={f} className="flex flex-col gap-1 text-xs">
              <span className="font-medium" style={{ fontFamily: 'var(--astra-font-code)' }}>{f}</span>
              <input
                className="control"
                value={previewSample[f] ?? ''}
                onChange={e => { setPreviewSample(s => ({ ...s, [f]: e.target.value })); resetPreview() }}
                aria-label={f}
                style={{ fontFamily: 'var(--astra-font-code)' }}
              />
            </label>
          ))}
        </div>
        <PreviewTerms preview={preview} />
      </section>

      <details>
        <summary className="cursor-pointer text-xs font-medium text-[color:var(--astra-text-muted)]">{t('rules.syntaxReference')}</summary>
        <div className="mt-2 flex flex-col gap-2 text-xs text-[color:var(--astra-text-muted)]">
          <p>{t('rules.syntaxIntro')}</p>
          <pre className="overflow-x-auto rounded-[length:var(--astra-radius-control)] bg-[color:var(--astra-surface-muted)] p-2 font-mono text-[11px] leading-relaxed">{`model_requested starts_with "gpt-4"
model_requested in gpt-4,gpt-4o && org_id != acme
client_ip == 10.0.0.1 || user_agent contains opencode`}</pre>
          <p>{t('rules.syntaxOutcome')}</p>
        </div>
      </details>
    </FormDrawer>
  )

  // Direct keyboard and pointer submissions to Check without leaving a stale form error after a retry.
  return <div className="contents" onSubmitCapture={event => {
    if (inScope && (!hasPreviewInputs || blocking || typeof preview !== 'string')) return
    event.preventDefault()
    event.stopPropagation()
    if (preview === 'idle') setPreview('required')
    checkButton.current?.focus()
  }}>{drawer}</div>
}
