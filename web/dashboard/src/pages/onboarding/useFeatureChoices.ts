import { useCallback, useEffect, useLayoutEffect, useRef, useState } from 'react'
import { getOrgCacheSettings, getOrgOriginalRetention, updateOrgCacheSettings, updateOrgOriginalRetention } from '../../api/orgSettings'
import {
  featureCacheWrite, featureChanges, featureClaim, featureDenied, featureFailedReads, featureItemKey, featureReconcileOutcomes,
  featureRows, featureSavedFromReads, featureSeedDraft, featureUnconfirmed,
  type FeatureAccess, type FeatureApplyOutcome, type FeatureCacheWrite, type FeatureDraft, type FeatureItem, type FeatureKind,
  type FeatureSaved, type FeatureTouched,
} from '../../lib/onboardingFeatures'
import { errorStatusClass } from './useOnboardingWizard'

type WriteResult = { item: FeatureItem; outcome: FeatureApplyOutcome; conflict: boolean; stop: boolean; sent: boolean }
// One owner per scope. Retiring the scope aborts its signal, so a write that
// has not reached the route yet (for example one waiting for the CSRF token)
// is never sent.
type Scope = { ticket: object; controller: AbortController }

// The pair a cache PATCH must carry, read right before the write (checked
// against the pair this page loaded by featureCacheWrite). Retention is a
// single-field write and needs no pre-read. null = the scope retired.
async function writePlan(
  org: string, item: FeatureItem, saved: FeatureSaved, live: () => boolean, signal: AbortSignal,
): Promise<FeatureCacheWrite | null> {
  if (item.kind !== 'cache') return { state: 'send', mode: undefined }
  if (!live()) return null
  const plan = featureCacheWrite(saved.cache, await getOrgCacheSettings(org, { signal }).catch(() => null))
  return live() ? plan : null
}

// The transport reports every attempt of the PATCH. `sent` is the write's
// dispatch history: true once any attempt reached fetch, and a replay that
// stops earlier does not erase it. Only the last attempt classifies a
// failure: one that never reached fetch did not leave the browser, and one
// the server rejected is a rejection even when its error body could not be
// read. A failure is a lost reply only when fetch was reached and no usable
// success response came back.
async function patchFeatureItem(
  org: string, item: FeatureItem, mode: string | undefined, signal: AbortSignal,
): Promise<{ outcome: FeatureApplyOutcome; sent: boolean }> {
  const last = { dispatched: false, status: undefined as number | undefined }
  let sent = false
  const opts = {
    signal,
    onAttempt: (dispatched: boolean, status?: number): void => {
      last.dispatched = dispatched
      last.status = status
      if (dispatched) sent = true
    },
  }
  try {
    if (item.kind === 'retention') await updateOrgOriginalRetention(org, item.next, opts)
    else await updateOrgCacheSettings(org, { cache_enabled: item.next, cache_mode: mode as 'off' | 'exact' | 'semantic' }, opts)
    return { outcome: { ok: true }, sent }
  } catch (err) {
    const detail = errorStatusClass(err)
    const rejected = last.status !== undefined
    const notSent = !last.dispatched && detail === 'network'
    return { outcome: { ok: false, detail: rejected ? String(last.status) : notSent ? 'not-sent' : detail }, sent }
  }
}

// One write through the existing api module only, after `live()` said the
// scope that planned it is still current. Its abort signal stops a request
// that has not started when the scope retires. A cache pair changed elsewhere
// is reported, never overwritten.
async function sendFeatureWrite(
  org: string, item: FeatureItem, saved: FeatureSaved, live: () => boolean, signal: AbortSignal,
): Promise<WriteResult | null> {
  const plan = await writePlan(org, item, saved, live, signal)
  if (plan === null || !live()) return null
  if (plan.state === 'conflict') return { item, outcome: { ok: false }, conflict: true, stop: true, sent: false }
  if (plan.state === 'unknown') return { item, outcome: { ok: false, detail: 'unknown' }, conflict: false, stop: true, sent: false }
  const { outcome, sent } = await patchFeatureItem(org, item, plan.mode, signal)
  return { item, outcome, conflict: false, stop: featureDenied(outcome), sent }
}

interface ChoiceState {
  ticket: Scope
  saved: FeatureSaved
  draft: FeatureDraft
  touched: FeatureTouched
  status: 'loading' | 'settled'
  outcomes: Record<string, FeatureApplyOutcome>
  /** Kinds whose PATCH reached fetch in this scope, in any attempt. */
  sent: FeatureKind[]
  applying: boolean
  conflict: boolean
}

const emptyState = (ticket: Scope): ChoiceState => ({
  ticket,
  saved: { retention: null, cache: null },
  draft: { retention: null, cache: null },
  touched: { retention: false, cache: false },
  status: 'loading',
  outcomes: {},
  sent: [],
  applying: false,
  conflict: false,
})

// A write result joins the state of the scope that sent it. A conflict is
// not a write attempt: it records no outcome and nothing was changed. The
// dispatch history is the write's own: a PATCH the server rejected stays a
// sent write when its replay fails before dispatch.
function recordWrite(s: ChoiceState, result: WriteResult): ChoiceState {
  const outcomes = result.conflict ? s.outcomes : { ...s.outcomes, [featureItemKey(result.item)]: result.outcome }
  const sent = result.sent ? [...new Set([...s.sent, result.item.kind])] : s.sent
  return { ...s, outcomes, sent, conflict: s.conflict || result.conflict }
}

// Write results of one feature; a new choice for that box retires them.
function withoutKind(outcomes: Record<string, FeatureApplyOutcome>, kind: FeatureKind): Record<string, FeatureApplyOutcome> {
  return Object.fromEntries(Object.entries(outcomes).filter(([key]) => !key.startsWith(`${kind}:`)))
}

// State machine of the first-run feature step. Each state belongs to one
// scope = (org, retention right, cache right), entered with a fresh ticket, so
// a render under another scope sees the empty state. Every async phase carries
// that scope's abort signal and re-checks the owner after each await before it
// dispatches or commits; a write already sent for a retired scope may complete
// on that org, and its result is dropped here.
export function useFeatureChoices(org: string, access: FeatureAccess): {
  saved: FeatureSaved
  draft: FeatureDraft
  setChoice: (kind: FeatureKind, next: boolean) => void
  status: 'loading' | 'settled'
  failedReads: FeatureKind[]
  /** The Apply list: pending writes and writes that failed in this scope. */
  changes: FeatureItem[]
  outcomes: Record<string, FeatureApplyOutcome>
  applying: boolean
  conflict: boolean
  unconfirmed: FeatureKind[]
  /** Kinds whose PATCH reached fetch in this scope, whatever came of it. */
  sent: FeatureKind[]
  /** A write of this scope is in flight or reached fetch. */
  afterWrite: boolean
  claim: { match: boolean; saved: boolean }
  apply: () => void
  reload: () => void
} {
  const scopeKey = `${org}\u0000${access.canRetain}\u0000${access.canCache}`
  const [ticket, setTicket] = useState(() => ({ scopeKey }))
  // React re-renders immediately, so no frame shows the previous scope.
  if (ticket.scopeKey !== scopeKey) setTicket({ scopeKey })
  const [state, setState] = useState<ChoiceState>(() => emptyState({ ticket, controller: new AbortController() }))
  const alive = useRef(true)
  const scope = useRef<Scope>({ ticket, controller: new AbortController() })
  const epoch = useRef(0)
  useEffect(() => {
    alive.current = true
    return () => { alive.current = false }
  }, [])
  // Committed synchronously with the render, before any awaiting phase runs.
  // The cleanup aborts the scope that owned the ticket, so its continuations
  // then see another owner whatever the abort rejection's timing.
  useLayoutEffect(() => {
    const own: Scope = { ticket, controller: new AbortController() }
    scope.current = own
    return () => own.controller.abort()
  }, [ticket])

  // Callers re-check their owner right before editing, so a stored state
  // from another owner is always an OLDER scope: the edit starts fresh.
  const edit = useCallback((owner: Scope, change: (s: ChoiceState) => ChoiceState) => {
    setState(s => change(s.ticket === owner ? s : emptyState(owner)))
  }, [])

  // Only endpoints the caller's role may use are read; the rest stay unknown.
  const load = useCallback(async (orgId: string, canRetain: boolean, canCache: boolean): Promise<FeatureSaved | null> => {
    const owner = scope.current
    const seen = ++epoch.current
    const { signal } = owner.controller
    const [retention, cache] = await Promise.allSettled([
      canRetain ? getOrgOriginalRetention(orgId, { signal }) : Promise.resolve('not-permitted'),
      canCache ? getOrgCacheSettings(orgId, { signal }) : Promise.resolve('not-permitted'),
    ])
    if (!alive.current || scope.current !== owner || epoch.current !== seen) return null
    const next = featureSavedFromReads(retention, cache)
    edit(owner, s => ({
      ...s, saved: next, draft: featureSeedDraft(s.draft, s.touched, next), status: 'settled',
      outcomes: featureReconcileOutcomes(s.outcomes, next),
    }))
    return next
  }, [edit])

  useEffect(() => {
    void load(org, access.canRetain, access.canCache)
  }, [org, access.canRetain, access.canCache, load])

  // The owner ref changes in a layout effect, which does not render, so state
  // is exposed only for the render's own ticket.
  const live = state.ticket.ticket === ticket ? state : emptyState(scope.current)
  const changes = featureRows(featureChanges(live.draft, live.saved), live.outcomes, live.saved)
  const failedReads = featureFailedReads(live.saved, access)
  const unconfirmed = featureUnconfirmed(live.sent, live.saved)
  const settled = live.status === 'settled'

  // Retry rides the same path: items already applied in this session are
  // skipped, so only failed or never-run writes are sent. The apply ends
  // with an authoritative read-back; nothing is claimed before it settles.
  const apply = useCallback(() => {
    const todo = changes.filter(item => live.outcomes[featureItemKey(item)]?.ok !== true)
    if (live.applying || todo.length === 0) return
    const owner = scope.current
    // The plan belongs to this render's scope; a click after another scope
    // replaced it plans nothing.
    if (owner.ticket !== ticket) return
    const current = () => alive.current && scope.current === owner
    const { saved } = live
    // A submitted box is the operator's choice: a later read no longer
    // re-seeds it while its saved state is known.
    const planned = Object.fromEntries(todo.map(item => [item.kind, true])) as FeatureTouched
    edit(owner, s => ({ ...s, applying: true, conflict: false, touched: { ...s.touched, ...planned } }))
    void (async () => {
      for (const item of todo) {
        const result = await sendFeatureWrite(org, item, saved, current, owner.controller.signal)
        // The write may have finished after its scope retired: drop it.
        if (!result || !current()) return
        edit(owner, s => recordWrite(s, result))
        if (result.stop) break
      }
      if (!current()) return
      await load(org, access.canRetain, access.canCache)
      // The read-back may have outlived the scope: the scope that replaced it
      // owns the state now.
      if (current()) edit(owner, s => ({ ...s, applying: false }))
    })()
  }, [access.canCache, access.canRetain, changes, edit, live, load, org, ticket])

  const reload = useCallback(() => { void load(org, access.canRetain, access.canCache) },
    [access.canCache, access.canRetain, load, org])

  // A box cannot change while its apply is in flight: a late result would
  // otherwise bring back a target the operator no longer sees.
  const setChoice = useCallback((kind: FeatureKind, next: boolean) => {
    edit(scope.current, s => (s.applying ? s : {
      ...s, draft: { ...s.draft, [kind]: next }, touched: { ...s.touched, [kind]: true }, outcomes: withoutKind(s.outcomes, kind),
    }))
  }, [edit])

  return {
    saved: live.saved, draft: live.draft, setChoice, status: live.status, failedReads, changes,
    outcomes: live.outcomes, applying: live.applying, conflict: live.conflict, unconfirmed, sent: live.sent,
    // A write of this scope is in flight or reached fetch: an unread value is
    // an unconfirmed result from the click on, never "nothing changed".
    afterWrite: live.applying || live.sent.length > 0,
    claim: featureClaim({
      changes, outcomes: live.outcomes, failedReads, unconfirmed, conflict: live.conflict, applying: live.applying, settled,
    }),
    apply, reload,
  }
}
