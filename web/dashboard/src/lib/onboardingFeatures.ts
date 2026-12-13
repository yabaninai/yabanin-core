// First-run feature choices (original-content retention + response cache):
// pure decisions over the two EXISTING org-settings reads/writes. No DOM, no
// fetch — the hook lives in pages/onboarding/useFeatureChoices.ts.
//
// Saved-state honesty rules:
//  - null = unknown (read failed, not permitted, still loading). An unknown
//    never seeds a default and never becomes a pending write.
//  - An INHERITED retention override (enabled === null) only means "no
//    explicit org choice": it is not a first-run signal (an operator can
//    restore inheritance on purpose). It seeds the retention box with a
//    checked DRAFT that is written only by Apply; the saved line keeps
//    showing the inherited state until then.
//  - The cache flag is its own persisted choice and has no inherited state:
//    the box always seeds from the saved flag and is written only when the
//    operator changes it.
//  - A saved explicit false stays false: the draft seeds from the saved value
//    on every later visit and is written again only through Apply.
import type { WizardApplyOutcome } from './onboarding.ts'

export type FeatureKind = 'retention' | 'cache'

/** Structural mirrors of api/orgSettings reads (this lib stays dependency-free). */
export interface FeatureRetentionSaved {
  enabled: boolean | null
  effective_enabled: boolean
  inherited: boolean
}
export interface FeatureCacheSaved {
  cache_enabled: boolean
  cache_mode: string
}
export interface FeatureSaved {
  retention: FeatureRetentionSaved | null
  cache: FeatureCacheSaved | null
}
/** One operator choice per feature; null = not seeded (saved state unknown). */
export interface FeatureDraft {
  retention: boolean | null
  cache: boolean | null
}
/** Which boxes the operator set (against boxes merely seeded from saved). */
export type FeatureTouched = Record<FeatureKind, boolean>
export interface FeatureAccess {
  ready: boolean
  /** Original-retention read/write: the server's org.update permission. */
  canRetain: boolean
  /** Cache-settings read/write: root-only on the server. */
  canCache: boolean
}
/** One explicit write an Apply performs (target value for the feature). */
export interface FeatureItem {
  kind: FeatureKind
  next: boolean
}

/** The server permission string (pkg/adminstore PermOrgUpdate). */
export const ORG_UPDATE_PERMISSION = 'org.update'

/** Maps the console permission hints onto the two server route gates. */
export function featureAccess(perms: {
  loading: boolean
  /** The settled identity; null when it could not be read. */
  me: unknown
  isRoot: boolean
  can: (permission: string) => boolean
}): FeatureAccess {
  // usePermissions answers every check with true when the identity is
  // unavailable, so an unknown identity must not be taken for a right here.
  const known = !perms.loading && perms.me !== null
  return { ready: known, canRetain: known && perms.can(ORG_UPDATE_PERMISSION), canCache: known && perms.isRoot }
}

export function isFeatureRetentionSaved(v: unknown): v is FeatureRetentionSaved {
  if (typeof v !== 'object' || v === null) return false
  const s = v as Record<string, unknown>
  const override = s.enabled === null || typeof s.enabled === 'boolean'
  return override && typeof s.effective_enabled === 'boolean' && typeof s.inherited === 'boolean'
}

export function isFeatureCacheSaved(v: unknown): v is FeatureCacheSaved {
  if (typeof v !== 'object' || v === null) return false
  const s = v as Record<string, unknown>
  return typeof s.cache_enabled === 'boolean' && typeof s.cache_mode === 'string'
}

/** A settled read (unvalidated network value) or one the role cannot make. */
export type FeatureRead = PromiseSettledResult<unknown> | 'not-permitted'

function readValue<T>(read: FeatureRead, valid: (v: unknown) => v is T): T | null {
  if (typeof read === 'string' || read.status !== 'fulfilled') return null
  return valid(read.value) ? read.value : null
}

/** Settled reads → saved state; every non-answer (failure, shape drift, not
    permitted) is unknown, never a default. */
export function featureSavedFromReads(retention: FeatureRead, cache: FeatureRead): FeatureSaved {
  return {
    retention: readValue(retention, isFeatureRetentionSaved),
    cache: readValue(cache, isFeatureCacheSaved),
  }
}

/** Which permitted reads stayed unknown after settling — a failure or shape
    drift (drives the honest retry notice). */
export function featureFailedReads(saved: FeatureSaved, access: FeatureAccess): FeatureKind[] {
  const failed: FeatureKind[] = []
  if (access.canRetain && saved.retention === null) failed.push('retention')
  if (access.canCache && saved.cache === null) failed.push('cache')
  return failed
}

/** true = no explicit first-run choice recorded; null = unknown. */
export function featureFresh(saved: FeatureSaved): boolean | null {
  if (saved.retention === null) return null
  return saved.retention.enabled === null
}

/** The initial boxes: checked on a fresh setup, otherwise the saved values. */
export function featureDraft(saved: FeatureSaved): FeatureDraft {
  const fresh = featureFresh(saved)
  const seed = (savedValue: boolean): boolean | null => (fresh === null ? null : fresh ? true : savedValue)
  return {
    retention: saved.retention === null ? null : seed(saved.retention.enabled === true),
    // The cache has its own persisted choice. Inherited retention does not
    // tell us whether the operator has already disabled caching.
    cache: saved.cache === null || fresh === null ? null : saved.cache.cache_enabled,
  }
}

/** A reload re-seeds every box the operator did not touch (a seeded value
 * must never outlive the read it came from). A touched box keeps the
 * operator's own value, across an unread answer included: the saved state
 * alone decides whether it can be written (featureChanges, featureRows). */
export function featureSeedDraft(draft: FeatureDraft, touched: FeatureTouched, saved: FeatureSaved): FeatureDraft {
  const seed = featureDraft(saved)
  const keep = (kind: FeatureKind): boolean | null => (touched[kind] && draft[kind] !== null ? draft[kind] : seed[kind])
  return { retention: keep('retention'), cache: keep('cache') }
}

function pendingWrite(next: boolean | null, saved: boolean | null, fresh: boolean | null): boolean | null {
  if (next === null || fresh === null) return null
  // A fresh setup has no recorded retention choice: that box is written
  // explicitly, even when it equals the platform default. The cache flag is
  // always a recorded choice and is written only when it differs.
  if (fresh || next !== (saved === true)) return next
  return null
}

/** The ordered writes Apply performs: only boxes that differ from the saved
    explicit choice. On a fresh setup the retention box is written explicitly,
    even when it equals the platform default. */
export function featureChanges(draft: FeatureDraft, saved: FeatureSaved): FeatureItem[] {
  const fresh = featureFresh(saved)
  const items: FeatureItem[] = []
  const retention = pendingWrite(draft.retention, saved.retention?.enabled ?? null, fresh)
  if (retention !== null) items.push({ kind: 'retention', next: retention })
  // The cache PATCH overwrites both fields, so it needs the saved mode.
  const cache = saved.cache === null || fresh === null ? null : pendingWrite(draft.cache, saved.cache.cache_enabled, false)
  if (cache !== null) items.push({ kind: 'cache', next: cache })
  return items
}

/** How a cache PATCH may proceed. The PATCH replaces both fields and the API
    has no version or precondition, so the mode is taken from a read made
    immediately before the write and compared with the pair this page loaded:
    a pair changed elsewhere is a conflict, never silently overwritten. This
    narrows the race to that read→write gap; it does not make the update
    atomic. */
export type FeatureCacheWrite =
  | { state: 'send'; mode: string | undefined }
  | { state: 'conflict' }
  | { state: 'unknown' }

const CACHE_MODES = ['off', 'exact', 'semantic']

export function featureCacheWrite(loaded: FeatureCacheSaved | null, current: unknown): FeatureCacheWrite {
  if (loaded === null || !isFeatureCacheSaved(current) || !CACHE_MODES.includes(current.cache_mode)) {
    return { state: 'unknown' }
  }
  if (current.cache_enabled !== loaded.cache_enabled || current.cache_mode !== loaded.cache_mode) {
    return { state: 'conflict' }
  }
  return { state: 'send', mode: current.cache_mode }
}

/** Keyed by kind AND target: a box changed after a successful write is a new
    write, never skipped as "already applied". */
export function featureItemKey(item: FeatureItem): string {
  return `${item.kind}:${item.next}`
}

/** Step badge: true only when every readable choice is saved and nothing is
 * pending, failed or still unconfirmed by the read-back of an apply; null
 * while anything is unknown or the caller can read neither. `rows` is the
 * Apply list. */
export function featureDone(
  draft: FeatureDraft, saved: FeatureSaved, access: FeatureAccess, rows: FeatureItem[] = featureChanges(draft, saved),
  applying = false,
): boolean | null {
  const retentionKnown = !access.canRetain || saved.retention !== null
  const cacheKnown = !access.canCache || saved.cache !== null
  if (!access.canRetain && !access.canCache) return null
  if (!retentionKnown || !cacheKnown || featureFresh(saved) === null) return null
  // A read-back still outstanding has confirmed nothing yet.
  if (applying || rows.length > 0) return false
  return true
}

/** Per-item apply outcome, same shape as the wizard's (outcome-authoritative). */
export type FeatureApplyOutcome = WizardApplyOutcome

/** Read-back after a reload. An ok outcome counts only while the server shows
 * that target; one that stopped matching is recorded as unsaved instead of
 * being dropped, so no other item's success stands for it. A failed write
 * keeps its own failure, except that one whose reply was lost (no usable
 * success response came back) is confirmed when the server shows its
 * target. An inherited override is a known value
 * that matches no explicit target. */
export function featureReconcileOutcomes(
  outcomes: Record<string, FeatureApplyOutcome>, saved: FeatureSaved,
): Record<string, FeatureApplyOutcome> {
  const next = { ...outcomes }
  // undefined = unread; null = inherited.
  const now: Record<FeatureKind, boolean | null | undefined> = {
    retention: saved.retention === null ? undefined : saved.retention.enabled,
    cache: saved.cache === null ? undefined : saved.cache.cache_enabled,
  }
  for (const [key, outcome] of Object.entries(next)) {
    const value = now[key.slice(0, key.indexOf(':')) as FeatureKind]
    if (value !== undefined) next[key] = reconciled(outcome, value !== null && value === key.endsWith(':true'))
  }
  return next
}

function reconciled(outcome: FeatureApplyOutcome, matches: boolean): FeatureApplyOutcome {
  if (outcome.ok) return matches ? outcome : { ok: false, detail: 'unsaved' }
  // Only a lost reply is confirmed by the read; a rejection stays rejected.
  return matches && outcome.detail === 'network' ? { ok: true } : outcome
}

/** Whether featureChanges can plan a write of this kind against `saved`: the
 * kind's own value is known and, for the cache, so is the freshness. */
export function featurePlannable(kind: FeatureKind, saved: FeatureSaved): boolean {
  return saved[kind] !== null && (kind === 'retention' || saved.retention !== null)
}

/** The rows of the Apply list: the pending writes plus every write whose
 * outcome is not ok. A failed write stays listed, with its own result and a
 * retry, even when the server already shows its target — but only while a
 * write of its kind can be planned (featurePlannable), because nothing is
 * offered against a state that cannot be written. A pending write of the same
 * box replaces an older result. */
export function featureRows(
  changes: FeatureItem[], outcomes: Record<string, FeatureApplyOutcome>, saved: FeatureSaved,
): FeatureItem[] {
  const failed = Object.keys(outcomes)
    .filter(key => outcomes[key].ok !== true && featurePlannable(key.slice(0, key.indexOf(':')) as FeatureKind, saved))
    .map(key => {
      const [kind, target] = key.split(':') as [FeatureKind, string]
      return { kind, next: target === 'true' }
    })
  const listed = new Set(changes.map(item => item.kind))
  return [...changes, ...failed.filter(item => !listed.has(item.kind))]
}

/** Writes that reached fetch whose saved state is still unknown after read-back. */
export function featureUnconfirmed(sent: FeatureKind[], saved: FeatureSaved): FeatureKind[] {
  return sent.filter(kind => saved[kind] === null)
}

/** What the Apply area may claim over its rows. Nothing reads as saved or as
 * matching while a value is unknown, a write is unconfirmed by read-back,
 * something is pending or failed, or an apply is still running. */
export function featureClaim(model: {
  changes: FeatureItem[]
  outcomes: Record<string, FeatureApplyOutcome>
  failedReads: FeatureKind[]
  unconfirmed: FeatureKind[]
  conflict: boolean
  applying: boolean
  settled: boolean
}): { match: boolean; saved: boolean } {
  const { changes, outcomes, failedReads, unconfirmed, conflict, applying, settled } = model
  if (!settled || applying || conflict || changes.length > 0) return { match: false, saved: false }
  if (failedReads.length > 0 || unconfirmed.length > 0) return { match: false, saved: false }
  if (Object.values(outcomes).some(o => o.ok !== true)) return { match: false, saved: false }
  return { match: Object.keys(outcomes).length === 0, saved: Object.keys(outcomes).length > 0 }
}

/** A denied write means the role no longer holds the right: later unsent
    writes of the same apply must not be dispatched under that role. */
export function featureDenied(outcome: FeatureApplyOutcome): boolean {
  return !outcome.ok && (outcome.detail === '401' || outcome.detail === '403')
}
