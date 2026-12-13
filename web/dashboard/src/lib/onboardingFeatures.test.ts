// Decision tables for the first-run feature choices. Expected values are
// hand-written from the server contract (org_original_retention.go,
// cache_handlers.go), never computed by the helpers under test.
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import assert from 'node:assert/strict'
import { describe, it } from 'node:test'

import {
  ORG_UPDATE_PERMISSION, featureAccess, featureChanges, featureDone, featureDraft, featureFresh, featureItemKey,
  featureCacheWrite, featureClaim, featureDenied, featureReconcileOutcomes, featureRows, featureSavedFromReads,
  featurePlannable, featureSeedDraft, featureUnconfirmed,
  type FeatureSaved,
} from './onboardingFeatures.ts'

const here = dirname(fileURLToPath(import.meta.url))
const repoRoot = join(here, '..', '..', '..', '..')
const fulfilled = <T,>(value: T): PromiseSettledResult<T> => ({ status: 'fulfilled', value })
const rejected = (): PromiseSettledResult<never> => ({ status: 'rejected', reason: new Error('read failed') })

const INHERITED = { enabled: null, effective_enabled: false, inherited: true }
const retentionRow = (enabled: boolean) => ({ enabled, effective_enabled: enabled, inherited: false })
const cacheRow = (cache_enabled: boolean, cache_mode = 'semantic') => ({ cache_enabled, cache_mode })
const UNKNOWN: FeatureSaved = { retention: null, cache: null }
const ROOT = { ready: true, canRetain: true, canCache: true }

describe('saved state from settled reads (unknown is never a default)', () => {
  it('answers, failures, shape drift and not-permitted map to saved or unknown', () => {
    assert.deepEqual(
      featureSavedFromReads(fulfilled(INHERITED), fulfilled(cacheRow(false))),
      { retention: INHERITED, cache: cacheRow(false) },
    )
    assert.deepEqual(featureSavedFromReads(rejected(), 'not-permitted'), UNKNOWN)
    // Shape drift on the wire (missing effective flag / non-boolean enabled).
    assert.equal(featureSavedFromReads(fulfilled({ enabled: true }), fulfilled(cacheRow(true))).retention, null)
    assert.equal(featureSavedFromReads(fulfilled({ enabled: 'yes', effective_enabled: true, inherited: false }), fulfilled(cacheRow(true))).retention, null)
    assert.equal(featureSavedFromReads(fulfilled(INHERITED), fulfilled({ cache_enabled: true })).cache, null)
  })

  it('fresh means no explicit first-run choice: only the inherited override', () => {
    assert.equal(featureFresh({ retention: INHERITED, cache: cacheRow(false) }), true)
    assert.equal(featureFresh({ retention: retentionRow(true), cache: cacheRow(true) }), false)
    assert.equal(featureFresh({ retention: retentionRow(false), cache: cacheRow(false) }), false, 'an explicit opt-out is a recorded choice')
    assert.equal(featureFresh(UNKNOWN), null)
    assert.equal(featureFresh({ retention: null, cache: cacheRow(true) }), null)
  })
})

describe('default checked on a fresh setup; saved values (incl. false) load on return', () => {
  it('fresh seed defaults on; inherited retention never overrides a separately saved cache opt-out', () => {
    assert.deepEqual(featureDraft({ retention: INHERITED, cache: cacheRow(true, 'exact') }), { retention: true, cache: true })
    assert.deepEqual(featureDraft({ retention: INHERITED, cache: cacheRow(false) }), { retention: true, cache: false })
  })

  it('a saved false stays false and a saved true stays true', () => {
    assert.deepEqual(featureDraft({ retention: retentionRow(false), cache: cacheRow(false) }), { retention: false, cache: false })
    assert.deepEqual(featureDraft({ retention: retentionRow(true), cache: cacheRow(true) }), { retention: true, cache: true })
    assert.deepEqual(featureDraft({ retention: retentionRow(true), cache: cacheRow(false) }), { retention: true, cache: false })
  })

  it('unknown never seeds a default', () => {
    assert.deepEqual(featureDraft(UNKNOWN), { retention: null, cache: null })
    // The cache flag alone cannot prove freshness (it has no inherited state).
    assert.deepEqual(featureDraft({ retention: null, cache: cacheRow(false) }), { retention: null, cache: null })
  })

  it('a reload re-seeds untouched boxes; a touched box keeps its value, across an unread answer included', () => {
    const untouched = { retention: false, cache: false }
    const touched = { retention: false, cache: true }
    // Untouched: the draft follows the fresh read, never the earlier seed.
    assert.deepEqual(featureSeedDraft({ retention: true, cache: true }, untouched, { retention: INHERITED, cache: cacheRow(false) }), { retention: true, cache: false })
    assert.deepEqual(featureSeedDraft({ retention: true, cache: false }, untouched, { retention: retentionRow(false), cache: cacheRow(true) }), { retention: false, cache: true })
    // Touched: the operator's value survives an unknown answer and a recovery
    // that shows another value; nothing is written against an unknown state.
    assert.deepEqual(featureSeedDraft({ retention: true, cache: false }, touched, { retention: retentionRow(true), cache: cacheRow(true) }), { retention: true, cache: false })
    assert.deepEqual(featureSeedDraft({ retention: true, cache: false }, touched, { retention: retentionRow(true), cache: null }), { retention: true, cache: false })
    assert.deepEqual(featureSeedDraft({ retention: true, cache: false }, touched, UNKNOWN), { retention: null, cache: false }, 'the untouched box is re-seeded to unknown, the submitted one keeps its value')
    const bothTouched = { retention: true, cache: true }
    assert.deepEqual(featureSeedDraft({ retention: true, cache: false }, bothTouched, { retention: retentionRow(false), cache: cacheRow(true) }), { retention: true, cache: false }, 'the submitted choice is not replaced by a disagreeing recovery')
    assert.deepEqual(featureSeedDraft({ retention: true, cache: false }, bothTouched, { retention: INHERITED, cache: cacheRow(true) }), { retention: true, cache: false }, 'inheritance after an unread answer is not a fresh setup for a submitted box')
  })
})

describe('pending writes: persist only through Apply, only what differs', () => {
  const fresh: FeatureSaved = { retention: INHERITED, cache: cacheRow(false) }

  it('a fresh setup writes both boxes explicitly, retention first', () => {
    assert.deepEqual(featureChanges({ retention: true, cache: true }, fresh), [
      { kind: 'retention', next: true }, { kind: 'cache', next: true },
    ])
    // Retention needs an explicit opt-out; the cache is already disabled.
    assert.deepEqual(featureChanges({ retention: false, cache: false }, fresh), [
      { kind: 'retention', next: false },
    ])
  })

  it('a returning org with matching saved values has nothing to write', () => {
    assert.deepEqual(featureChanges({ retention: false, cache: false }, { retention: retentionRow(false), cache: cacheRow(false) }), [])
    assert.deepEqual(featureChanges({ retention: true, cache: true }, { retention: retentionRow(true), cache: cacheRow(true) }), [])
    assert.deepEqual(featureChanges({ retention: true, cache: false }, { retention: retentionRow(true), cache: cacheRow(false) }), [])
  })

  it('only the changed box is written on a returning org', () => {
    const saved: FeatureSaved = { retention: retentionRow(false), cache: cacheRow(false) }
    assert.deepEqual(featureChanges({ retention: true, cache: false }, saved), [{ kind: 'retention', next: true }])
    assert.deepEqual(featureChanges({ retention: false, cache: true }, saved), [{ kind: 'cache', next: true }])
  })

  it('unknown boxes and an unread cache are never written', () => {
    assert.deepEqual(featureChanges({ retention: null, cache: true }, fresh), [{ kind: 'cache', next: true }])
    assert.deepEqual(featureChanges({ retention: true, cache: null }, fresh), [{ kind: 'retention', next: true }])
    // No retention read: freshness unknown, so nothing defaults to pending.
    assert.deepEqual(featureChanges({ retention: true, cache: true }, { retention: null, cache: cacheRow(false) }), [])
  })

  it('the outcome key carries the target, so a changed box is a new write', () => {
    assert.equal(featureItemKey({ kind: 'cache', next: true }), 'cache:true')
    assert.notEqual(featureItemKey({ kind: 'cache', next: true }), featureItemKey({ kind: 'cache', next: false }))
  })
})

describe('the cache PATCH never writes a mode this page did not just read', () => {
  const loaded = cacheRow(false, 'exact')

  it('sends the mode read immediately before the write', () => {
    assert.deepEqual(featureCacheWrite(loaded, cacheRow(false, 'exact')), { state: 'send', mode: 'exact' })
  })

  it('a pair changed elsewhere is an explicit conflict, not an overwrite', () => {
    assert.deepEqual(featureCacheWrite(loaded, cacheRow(true, 'exact')), { state: 'conflict' })
    assert.deepEqual(featureCacheWrite(loaded, cacheRow(false, 'off')), { state: 'conflict' })
  })

  it('an unread or invalid current pair cannot be written', () => {
    assert.deepEqual(featureCacheWrite(loaded, null), { state: 'unknown' })
    assert.deepEqual(featureCacheWrite(loaded, cacheRow(false, 'fast')), { state: 'unknown' })
    assert.deepEqual(featureCacheWrite(null, cacheRow(false, 'exact')), { state: 'unknown' })
  })
})

describe('saved / matching claims need an authoritative read-back', () => {
  const claim = (over: Partial<Parameters<typeof featureClaim>[0]>) => featureClaim({
    changes: [], outcomes: {}, failedReads: [], unconfirmed: [], conflict: false, applying: false, settled: true, ...over,
  })

  it('nothing is claimed while loading, applying, pending, unknown or in conflict', () => {
    assert.deepEqual(claim({ applying: true }), { match: false, saved: false })
    assert.deepEqual(claim({ settled: false }), { match: false, saved: false })
    assert.deepEqual(claim({ changes: [{ kind: 'cache', next: true }] }), { match: false, saved: false })
    // A failed initial read is unknown, never "matches what is saved".
    assert.deepEqual(claim({ failedReads: ['retention'] }), { match: false, saved: false })
    assert.deepEqual(claim({ unconfirmed: ['cache'] }), { match: false, saved: false })
    assert.deepEqual(claim({ conflict: true }), { match: false, saved: false })
    assert.deepEqual(claim({ outcomes: { 'cache:true': { ok: false, detail: '500' } } }), { match: false, saved: false })
  })

  it('matches only with no write attempt; saved only with a confirmed ok outcome', () => {
    assert.deepEqual(claim({}), { match: true, saved: false })
    assert.deepEqual(claim({ outcomes: { 'cache:true': { ok: true } } }), { match: false, saved: true })
  })

  it('a write whose state is still unread after read-back is unconfirmed', () => {
    assert.deepEqual(featureUnconfirmed(['retention', 'cache'], { retention: retentionRow(true), cache: null }), ['cache'])
    assert.deepEqual(featureUnconfirmed(['cache'], { retention: null, cache: cacheRow(true) }), [])
  })

  it('only 401/403 stop the unsent writes of the same apply', () => {
    assert.equal(featureDenied({ ok: false, detail: '403' }), true)
    assert.equal(featureDenied({ ok: false, detail: '401' }), true)
    assert.equal(featureDenied({ ok: false, detail: '500' }), false)
    assert.equal(featureDenied({ ok: true }), false)
  })
})

describe('outcome reconciliation and step badge', () => {
  it('an outcome counts only while the server shows its target', () => {
    const ok = { 'cache:true': { ok: true }, 'retention:true': { ok: false, detail: '500' } }
    const kept = featureReconcileOutcomes(ok, { retention: retentionRow(false), cache: cacheRow(true) })
    assert.deepEqual(kept, ok, 'the ok target is still saved and the failed one is kept')
    const moved = featureReconcileOutcomes(ok, { retention: retentionRow(false), cache: cacheRow(false) })
    assert.deepEqual(moved, { 'cache:true': { ok: false, detail: 'unsaved' }, 'retention:true': { ok: false, detail: '500' } }, 'a target no longer saved is recorded as unsaved; failures are kept')
    // Response lost after the commit: the read-back, not the PATCH reply, decides.
    assert.deepEqual(featureReconcileOutcomes({ 'cache:true': { ok: false, detail: 'network' } }, { retention: retentionRow(false), cache: cacheRow(true) }), { 'cache:true': { ok: true } })
    // An unknown read-back neither confirms nor refutes.
    assert.deepEqual(featureReconcileOutcomes(ok, { retention: null, cache: null }), ok)
    // A rejected or never-sent write keeps its own failure for a value set elsewhere:
    // no credit, and no other item's success can stand for it.
    const elsewhere = { retention: retentionRow(false), cache: cacheRow(true) }
    for (const detail of ['403', '500', 'unknown', 'not-sent']) {
      assert.deepEqual(featureReconcileOutcomes({ 'cache:true': { ok: false, detail } }, elsewhere), { 'cache:true': { ok: false, detail } }, detail)
    }
    // An inherited override is known and matches no explicit target.
    const inherited = { retention: INHERITED, cache: cacheRow(true) }
    assert.deepEqual(featureReconcileOutcomes({ 'retention:false': { ok: true } }, inherited), { 'retention:false': { ok: false, detail: 'unsaved' } }, 'the explicit Off is no longer saved')
    assert.deepEqual(featureReconcileOutcomes({ 'retention:false': { ok: false, detail: 'network' } }, inherited), { 'retention:false': { ok: false, detail: 'network' } })
    assert.deepEqual(featureReconcileOutcomes({ 'retention:true': { ok: false, detail: 'network' } }, inherited), { 'retention:true': { ok: false, detail: 'network' } }, 'inheritance is not a saved On either')
  })

  it('the Apply list keeps a failed write until retried, only while its kind can be written', () => {
    const pending = [{ kind: 'cache', next: true }] as const
    const failed = { 'retention:false': { ok: false, detail: '500' }, 'cache:true': { ok: true } }
    const known = { retention: retentionRow(false), cache: cacheRow(true) }
    assert.deepEqual(featureRows([...pending], failed, known), [{ kind: 'cache', next: true }, { kind: 'retention', next: false }])
    assert.deepEqual(featureRows([], failed, known), [{ kind: 'retention', next: false }], 'listed although the server shows the target')
    assert.deepEqual(featureRows([], failed, { retention: null, cache: cacheRow(true) }), [], 'nothing is offered for an unread value')
    assert.deepEqual(featureRows([], { 'cache:true': { ok: true } }, known), [], 'a saved write leaves the list')
    // A failed write is offered only while a write of its kind can be planned.
    const cacheFailed = { 'cache:true': { ok: false, detail: '500' } }
    assert.deepEqual(featureRows([], cacheFailed, known), [{ kind: 'cache', next: true }], 'a failed cache write is offered for a retry once it can be planned')
    assert.deepEqual(featureRows([], cacheFailed, { retention: null, cache: cacheRow(true) }), [], 'no cache retry while the freshness is unknown, although the cache pair is readable')
    assert.deepEqual(featureRows([], failed, { retention: INHERITED, cache: null }), [{ kind: 'retention', next: false }], 'a retention retry needs only its own value')
    for (const state of [known, UNKNOWN, { retention: null, cache: cacheRow(true) }, { retention: INHERITED, cache: null }, { retention: retentionRow(true), cache: cacheRow(true) }]) {
      const both = { retention: true, cache: true }
      for (const kind of ['retention', 'cache'] as const) {
        assert.equal(featureChanges(both, state).some(item => item.kind === kind), featurePlannable(kind, state) && state[kind === 'retention' ? 'retention' : 'cache'][kind === 'retention' ? 'enabled' : 'cache_enabled'] !== true, `${kind} is planned exactly when it is plannable and differs`)
      }
    }
    assert.deepEqual(featureRows([{ kind: 'retention', next: true }], failed, known), [{ kind: 'retention', next: true }], 'a pending write of the same box replaces its older result')
  })

  it('done only when every readable choice is explicit and saved', () => {
    const savedOff: FeatureSaved = { retention: retentionRow(false), cache: cacheRow(false) }
    assert.equal(featureDone({ retention: false, cache: false }, savedOff, ROOT), true)
    assert.equal(featureDone({ retention: true, cache: false }, savedOff, ROOT), false, 'a pending change keeps the step open')
    assert.equal(featureDone({ retention: true, cache: true }, { retention: INHERITED, cache: cacheRow(false) }, ROOT), false, 'fresh = not done (nothing persisted yet)')
    assert.equal(featureDone({ retention: null, cache: null }, UNKNOWN, ROOT), null, 'unknown is never done')
    const orgAdmin = { ready: true, canRetain: true, canCache: false }
    assert.equal(featureDone({ retention: false, cache: null }, { retention: retentionRow(false), cache: null }, orgAdmin), true, 'an unreadable cache does not block the badge')
    assert.equal(featureDone({ retention: null, cache: null }, UNKNOWN, { ready: true, canRetain: false, canCache: false }), null)
    assert.equal(featureDone({ retention: false, cache: false }, savedOff, ROOT, [{ kind: 'cache', next: true }]), false, 'a listed failed write keeps the step open')
    assert.equal(featureDone({ retention: false, cache: false }, savedOff, ROOT, [], true), false, 'a read-back still outstanding has confirmed nothing')
  })
})

describe('access mirrors the two server route gates', () => {
  const perms = (loading: boolean, isRoot: boolean, granted: string[], me: unknown = {}) => ({
    loading, isRoot, me, can: (p: string) => me !== null && !loading && (isRoot || granted.includes(p)),
  })

  it('an unread identity is not a right: the step is not ready and nothing is readable or writable', () => {
    const failOpen = { loading: false, isRoot: true, me: null, can: () => true }
    assert.deepEqual(featureAccess(failOpen), { ready: false, canRetain: false, canCache: false })
  })

  it('retention needs org.update, cache needs root; unknown rights are not advertised', () => {
    assert.deepEqual(featureAccess(perms(true, false, ['org.update'])), { ready: false, canRetain: false, canCache: false })
    assert.deepEqual(featureAccess(perms(false, false, ['org.update'])), { ready: true, canRetain: true, canCache: false })
    assert.deepEqual(featureAccess(perms(false, false, ['requests.read'])), { ready: true, canRetain: false, canCache: false })
    assert.deepEqual(featureAccess(perms(false, true, [])), { ready: true, canRetain: true, canCache: true })
  })

  it('vocabulary is the server vocabulary', () => {
    const permissions = readFileSync(join(repoRoot, 'pkg', 'adminstore', 'permissions.go'), 'utf8')
    assert.match(permissions, new RegExp(`PermOrgUpdate\\s+Permission = "${ORG_UPDATE_PERMISSION}"`))
    assert.match(permissions, new RegExp(`string\\(RoleOrgAdmin\\):\\s+permSet\\([^)]*PermOrgUpdate`), 'org-admin holds org.update')
    const operator = permissions.match(/string\(RoleOperator\):\s+permSet\([^)]*\)/)?.[0] ?? ''
    assert.ok(operator.length > 0 && !operator.includes('PermOrgUpdate'), 'operator does not')
    const routes = readFileSync(join(repoRoot, 'services', 'admin', 'handlers', 'router_orgs.go'), 'utf8')
    const gated = routes.match(/retention := protected\.With\(h\.RequireOrgPermission\(adminstore\.PermOrgUpdate\)\)[\s\S]*?original-retention", h\.UpdateOrgOriginalRetention\(\)\)/)?.[0]
    assert.ok(gated, 'original-retention GET/PATCH sit under the org.update permission gate')
    const rootMount = routes.slice(routes.indexOf('func (h *AdminHandlers) mountOrgsRoot'))
    assert.match(rootMount, /cache-settings", h\.UpdateOrgCacheSettings\(\)/, 'cache-settings PATCH sits in the root-only mount')
  })
})
