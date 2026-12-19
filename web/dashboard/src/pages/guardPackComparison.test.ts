import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import type { GuardPackCoverage } from '../api/guardPacks.ts'
import { comparableReviews, comparisonRequest, confirmedChanges, createGuardPackReview, type SignedReview } from './guardPacksModel.ts'

const before: GuardPackCoverage = {
  pack_id: 'alpha', pack_version: '1', digest: 'a'.repeat(64), key_id: 'old-key',
  scenarios: [
    { ev_id: 'EV-A01', state: 'unknown', reason: '' },
    { ev_id: 'EV-A02', state: 'covered', reason: '' },
    { ev_id: 'EV-A03', state: 'partial', reason: 'PDF only' },
    { ev_id: 'EV-A04', state: 'not_covered', reason: 'Scans excluded' },
    { ev_id: 'EV-A05', state: 'not_covered', reason: 'Audio excluded' },
    { ev_id: 'EV-A06', state: 'partial', reason: 'English only' },
    { ev_id: 'EV-A07', state: 'covered', reason: '' },
    { ev_id: 'EV-A08', state: 'unknown', reason: '' },
  ],
}
const after: GuardPackCoverage = {
  pack_id: 'alpha', pack_version: '2', digest: 'b'.repeat(64), key_id: 'new-key',
  scenarios: [
    { ev_id: 'EV-A01', state: 'covered', reason: '' },
    { ev_id: 'EV-A02', state: 'unknown', reason: '' },
    { ev_id: 'EV-A03', state: 'partial', reason: 'Text only' },
    { ev_id: 'EV-A04', state: 'partial', reason: 'Scans excluded' },
    ...before.scenarios.slice(4),
  ],
}
const report = {
  current: after, previous: before, changed_scenarios: ['EV-A01', 'EV-A02', 'EV-A03', 'EV-A04'],
}

function reviewed(coverage: GuardPackCoverage, manifest: string): SignedReview {
  const { pack_id, pack_version, digest } = coverage
  const row = { dir: `${pack_id}/versions/${pack_version}`, pack_id, pack_version, signature_declared: true }
  const review = createGuardPackReview(row, {
    status: 'valid', pack_id, pack_version, digest, manifest_sha256: manifest, signed_coverage: coverage,
  })
  assert.ok(review?.signedCoverage)
  return { ...review, signedCoverage: review.signedCoverage }
}

const current = reviewed(after, 'd'.repeat(64))
const previous = reviewed(before, 'c'.repeat(64))

describe('signed coverage comparison', () => {
  it('keeps the selected direction and sends each reviewed pin without claims or sample data', () => {
    const pin1 = { version: '1', manifest_sha256: 'c'.repeat(64), digest: 'a'.repeat(64), key_id: 'old-key' }
    const pin2 = { version: '2', manifest_sha256: 'd'.repeat(64), digest: 'b'.repeat(64), key_id: 'new-key' }
    assert.deepEqual(comparisonRequest(current, previous), { pack_id: 'alpha', current: pin2, previous: pin1 })
    assert.deepEqual(comparisonRequest(previous, current), { pack_id: 'alpha', current: pin1, previous: pin2 })
  })

  it('requires two reviewed signed versions of one pack with distinct payloads', () => {
    const unsigned = { ...previous, signedCoverage: undefined }
    const other = reviewed({ ...before, pack_id: 'beta' }, 'e'.repeat(64))
    assert.deepEqual(comparableReviews([null, unsigned, current, other]), [])
    assert.deepEqual(comparableReviews([null, unsigned, current, other, previous]), [current, previous])
    for (const alternative of [
      other, current,
      reviewed({ ...before, pack_version: '2' }, 'c'.repeat(64)),
      reviewed({ ...before, digest: after.digest }, 'c'.repeat(64)),
    ]) {
      assert.deepEqual(comparableReviews([current, alternative]), [])
      assert.equal(comparisonRequest(current, alternative), null)
      assert.equal(confirmedChanges(report, current, alternative), null)
    }
  })

  it('counts added, removed, reason-only and state-only changes in scenario order', () => {
    assert.deepEqual(confirmedChanges(structuredClone(report), current, previous), ['EV-A01', 'EV-A02', 'EV-A03', 'EV-A04'])
    const unchanged = { ...after, scenarios: structuredClone(before.scenarios) }
    const same = { ...report, current: unchanged, changed_scenarios: [] }
    assert.deepEqual(confirmedChanges(same, reviewed(unchanged, 'e'.repeat(64)), previous), [])
  })

  it('rejects replies with an incomplete, invented or unordered list of changes', () => {
    const reject = (reply: unknown) => assert.equal(confirmedChanges(reply, current, previous), null)
    reject(null)
    reject({ current: after, previous: before })
    reject({ ...report, extra: true })
    reject({ ...report, current: before, previous: after })
    for (const changed_scenarios of [
      undefined, null, {}, [], 'EV-A01', ['EV-A01', 'EV-A02', 'EV-A04'],
      ['EV-A01', 'EV-A02', 'EV-A04', 'EV-A03'], ['EV-A01', 'EV-A02', 'EV-A02', 'EV-A04'],
      [...report.changed_scenarios, 'EV-A08'],
    ]) reject({ ...report, changed_scenarios })
  })

  for (const side of ['current', 'previous'] as const) {
    it(`rejects changed identities, claims and extra fields on the ${side} report`, () => {
      const coverage = report[side]
      const rows = coverage.scenarios
      const reject = (value: unknown) => assert.equal(confirmedChanges({ ...report, [side]: value }, current, previous), null)
      reject(null)
      for (const patch of [
        { pack_id: 'beta' }, { pack_version: '3' }, { digest: 'f'.repeat(64) }, { key_id: 'other' },
        { key_id: undefined }, { evidence_test: 'private' }, { scenarios: rows.slice(1) },
        { scenarios: [...rows].reverse() }, { scenarios: [...rows, rows[0]] },
      ]) reject({ ...coverage, ...patch })
      for (const patch of [
        { ev_id: 'EV-A08' }, { state: 'not_covered' }, { reason: 'PDF only ' }, { evidence_test: 'private' },
      ]) reject({ ...coverage, scenarios: rows.map((row, i) => i === 2 ? { ...row, ...patch } : row) })
    })
  }
})
