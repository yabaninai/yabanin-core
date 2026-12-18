import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { activateGuardPack, rollbackGuardPack, simulateGuardPack, validateGuardPack } from '../api/guardPacks.ts'
import { resetCsrf } from '../api/transport.ts'
import {
  activateRequestBody, createGuardPackReview, durableVersionLabel, filterGuardPackJournal, findingSelections, guardPackErrorView,
  isActivePackRow, matchesSimulation, packRows, parseIdentityPart, reviewablePackRow, reviewForRow, selectSimulationPackRow,
  simulateRequestBody, simulationInvalidatesReview, statusView,
} from './guardPacksModel.ts'

const manifestSha256 = '0123456789abcdef'.repeat(4)

describe('guard pack simulation response', () => {
  const finding = { detector: 'pack:α:rule 1', category: 'secret', start: 0, end: 6, confidence: 1 }
  const reply = {
    status: 'simulated', pack_id: 'alpha', pack_version: '1', manifest_sha256: manifestSha256, digest: 'd'.repeat(64),
    total_findings: 1, truncated: false, findings: [finding], categories: ['secret'],
  }
  const matches = (value: unknown) => matchesSimulation(value, 'alpha', '1')

  it('accepts opaque metadata, empty categories and exact truncation at 100', () => {
    assert.ok(matches(reply))
    assert.ok(matches({ ...reply, categories: undefined }))
    assert.ok(matches({ ...reply, categories: null, total_findings: 0, findings: [] }))
    const findings = Array(100).fill(finding)
    assert.ok(matches({ ...reply, total_findings: 100, findings }))
    assert.ok(matches({ ...reply, total_findings: 101, truncated: true, findings }))
    assert.ok(!matches({ ...reply, total_findings: 101, findings: [...findings, finding] }))
  })

  it('rejects untrusted identities, counts and finding metadata', () => {
    for (const value of [undefined, null, [], false, 0, 'text']) assert.ok(!matches(value))
    for (const patch of [
      { status: 'valid' }, { pack_id: 'beta' }, { pack_version: '2' }, { manifest_sha256: null }, { digest: {} },
      { total_findings: 0.5 }, { total_findings: -1 }, { total_findings: Number.MAX_SAFE_INTEGER + 1 },
      { truncated: 'false' }, { truncated: true }, { total_findings: 2 }, { total_findings: 101, truncated: true },
      { findings: undefined }, { findings: null }, { findings: [null] }, { findings: 'x' },
      { categories: ['secret', {}] }, { categories: 'secret' },
    ]) assert.ok(!matches({ ...reply, ...patch }))
    for (const patch of [{ category: {} }, { detector: false }, { detector: '' }, { confidence: null }, { confidence: Infinity }]) {
      assert.ok(!matches({ ...reply, findings: [{ ...finding, ...patch }] }))
    }
  })
})

describe('guard pack finding locations', () => {
  it('maps overlapping and repeated byte ranges in response order, preserving combining marks and line breaks', () => {
    const ranges = [
      { start: 7, end: 10 }, { start: 1, end: 7 }, { start: 3, end: 8 },
      { start: 7, end: 10 }, { start: 8, end: 10 }, { start: 10, end: 12 }, { start: 0, end: 12 },
    ]
    assert.deepEqual(findingSelections('Aя😺e\u0301\nZ', ranges), [
      [4, 6], [1, 4], [2, 5], [4, 6], [5, 6], [6, 8], [0, 8],
    ])
  })

  it('never rounds, coerces or clamps malformed findings and keeps adjacent valid findings usable', () => {
    const malformed = [
      { start: -1, end: 2 }, { start: 0, end: 7 }, { start: 2, end: 2 }, { start: 6, end: 0 },
      { start: 1, end: 2 }, { start: 0, end: 3 }, { start: 4, end: 6 }, { start: 2, end: 5 },
      { start: 0.5, end: 6 }, { start: 0, end: NaN }, { start: 0, end: Infinity },
      { start: 2, end: Number.MAX_SAFE_INTEGER + 1 }, { start: '0', end: 6 }, { start: 2 }, { end: 6 },
      { start: null, end: 6 }, { start: 0, end: true },
    ] as { start: number; end: number }[]
    const findings = [{ start: 0, end: 2 }, ...malformed, { start: 2, end: 6 }]
    assert.deepEqual(findingSelections('я😺', findings), [[0, 1], ...malformed.map(() => null), [1, 3]])
    assert.deepEqual(findingSelections('', [{ start: 0, end: 1 }]), [null])
    assert.deepEqual(findingSelections('abc', []), [])
  })

  it('locates a three-byte character at the end of a large sample for every returned detector', () => {
    const findings = Array.from({ length: 100 }, () => ({ start: 120000, end: 120003 }))
    assert.deepEqual(findingSelections('😺'.repeat(30000) + '終', findings), findings.map(() => [60000, 60001]))
  })
})

describe('guard packs wire payloads', () => {
  it('simulate body carries pack_id/version/sample verbatim', () => {
    assert.deepEqual(simulateRequestBody('alpha', '1', 'hello'), { pack_id: 'alpha', version: '1', sample: 'hello' })
  })
  it('activate body carries pack_id/version verbatim (no invented fields)', () => {
    assert.deepEqual(activateRequestBody('alpha', '2.0'), { pack_id: 'alpha', version: '2.0' })
    const body = activateRequestBody('alpha', '1') as Record<string, unknown>
    assert.deepEqual(Object.keys(body).sort(), ['pack_id', 'version'])
  })
  it('activate body includes the exact reviewed manifest SHA-256 when supplied', () => {
    assert.deepEqual(activateRequestBody('alpha', '2.0', manifestSha256), {
      pack_id: 'alpha', version: '2.0', expected_manifest_sha256: manifestSha256,
    })
  })
  it('preserves legacy callers and refuses unsafe revisions before any write', async t => {
    const posts: unknown[] = []
    t.after(resetCsrf)
    t.mock.method(globalThis, 'fetch', async (url: string, init?: RequestInit) => {
      if (url === '/auth/csrf') return Response.json({ csrf_token: 'fixture' })
      posts.push([url, JSON.parse(String(init?.body))])
      return Response.json({ status: 'ok' })
    })
    await activateGuardPack('alpha', '1', undefined, manifestSha256)
    await rollbackGuardPack()
    assert.deepEqual(posts, [
      ['/api/guard-packs/activate', { pack_id: 'alpha', version: '1', expected_manifest_sha256: manifestSha256 }],
      ['/api/guard-packs/rollback', {}],
    ])
    for (const revision of [-1, 0.5, NaN, Infinity, Number.MAX_SAFE_INTEGER + 1]) {
      await assert.rejects(activateGuardPack('alpha', '1', undefined, manifestSha256, revision), RangeError)
      await assert.rejects(rollbackGuardPack(undefined, revision), RangeError)
    }
    assert.equal(posts.length, 2)
  })
})

describe('guard pack activation review', () => {
  const row = { dir: 'alpha', pack_id: 'alpha', pack_version: '2.0' }
  const valid = { status: 'valid', pack_id: 'alpha', pack_version: '2.0', digest: 'd'.repeat(64), manifest_sha256: manifestSha256 }

  it('uses the full manifest hash, not the canonical digest', () => {
    const review = createGuardPackReview(row, valid)
    assert.deepEqual(review, { dir: 'alpha', packId: 'alpha', version: '2.0', manifestSha256 })
    assert.equal(reviewForRow(row, review ?? undefined), review)
  })

  it('rejects absent, malformed, failed, and mismatched validation results', () => {
    for (const result of [undefined, null, { ...valid, status: 'simulated' }, { ...valid, pack_id: 'other' }, { ...valid, pack_version: '2' }]) {
      assert.equal(createGuardPackReview(row, result), null)
    }
    for (const hash of [undefined, null, 123, '', manifestSha256.toUpperCase(), manifestSha256.slice(1), `${manifestSha256}\n`, 'z'.repeat(64)]) {
      assert.equal(createGuardPackReview(row, { ...valid, manifest_sha256: hash }), null)
    }
  })

  it('never transfers review to another directory, pack, version, or unhealthy row', () => {
    const review = createGuardPackReview(row, valid)
    assert.ok(review)
    for (const other of [{ ...row, dir: 'other' }, { ...row, pack_id: 'other' }, { ...row, pack_version: '2' }, { ...row, error: 'unloadable' }]) {
      assert.equal(reviewForRow(other, review), null)
    }
    assert.equal(reviewForRow(row, undefined), null)
    assert.equal(createGuardPackReview({ ...row, dir: 'other' }, valid), null)
    const special = createGuardPackReview({ ...row, dir: '__proto__', pack_id: '__proto__' }, { ...valid, pack_id: '__proto__' })
    assert.equal(special?.dir, '__proto__')
    assert.equal(reviewForRow(row, { ...review, manifestSha256: '' }), null)
    assert.equal(createGuardPackReview({ dir: row.dir }, valid), null)
    assert.equal(createGuardPackReview({ ...row, dir: '' }, valid), null)
  })

  it('invalidates review only for a simulation of the same pack version without the same hash', () => {
    const review = createGuardPackReview(row, valid)
    assert.ok(review)
    assert.equal(simulationInvalidatesReview(review, 'alpha', '2.0', manifestSha256), false)
    assert.equal(simulationInvalidatesReview(review, 'alpha', '2.0', 'b'.repeat(64)), true)
    assert.equal(simulationInvalidatesReview(review, 'alpha', '2.0', undefined), true)
    assert.equal(simulationInvalidatesReview(review, 'alpha', '3.0', 'b'.repeat(64)), false)
    assert.equal(simulationInvalidatesReview(review, 'other', '2.0', 'b'.repeat(64)), false)
    assert.equal(simulationInvalidatesReview({ packId: 'alpha', version: '2.0' }, 'alpha', '2.0', manifestSha256), true)
  })
})

describe('versioned guard pack rows', () => {
  const first = { dir: 'ru/versions/1', pack_id: 'ru', pack_version: '1' }
  const second = { dir: 'ru/versions/2', pack_id: 'ru', pack_version: '2' }
  const mismatched = { ...second, dir: 'ru/versions/3' }
  const valid = { status: 'valid', pack_id: 'ru', pack_version: '2', digest: 'd'.repeat(64), manifest_sha256: manifestSha256 }

  it('binds validation to the exact directory, pack and version', () => {
    const review = createGuardPackReview(second, valid)
    assert.deepEqual(review, { dir: 'ru/versions/2', packId: 'ru', version: '2', manifestSha256 })
    assert.equal(reviewForRow(second, review ?? undefined), review)
    assert.equal(reviewForRow(first, review ?? undefined), null)
    assert.equal(reviewForRow({ ...second, dir: 'ru' }, review ?? undefined), null)
    assert.equal(createGuardPackReview(first, valid), null)
    assert.equal(createGuardPackReview(second, { ...valid, pack_id: 'ru/versions/2' }), null)
  })

  it('rejects mismatched directories and path-shaped pack IDs or versions', () => {
    for (const row of [
      mismatched,
      { ...second, dir: 'elsewhere/versions/2' },
      { ...second, dir: 'ru//versions/2' },
      { ...second, dir: 'ru/versions/2/' },
      { ...second, dir: 'ru/versions/./2' },
      { ...second, pack_id: 'ru/versions/2' },
      { ...second, dir: 'ru/../other', pack_id: 'ru/../other' },
      { ...second, dir: 'ru\\other', pack_id: 'ru\\other' },
      { ...second, dir: 'ru/versions/..', pack_version: '..' },
      { ...second, dir: 'ru/versions/../2', pack_version: '../2' },
      { ...second, dir: 'ru/versions/2\n', pack_version: '2\n' },
    ]) {
      assert.equal(reviewablePackRow(row), false, JSON.stringify(row))
    }
  })

  it('selects the requested revision by directory and falls back to the first reviewable row', () => {
    const rows = [mismatched, first, second]
    assert.equal(selectSimulationPackRow(rows, ''), first)
    assert.equal(selectSimulationPackRow(rows, second.dir), second)
    assert.equal(selectSimulationPackRow(rows, mismatched.dir), first)
    assert.equal(selectSimulationPackRow([mismatched], mismatched.dir), null)
  })

  it('sends pack ID and version, not the selected directory, in each operation', async t => {
    const posts: unknown[] = []
    t.after(resetCsrf)
    t.mock.method(globalThis, 'fetch', async (url: string, init?: RequestInit) => {
      if (url === '/auth/csrf') return Response.json({ csrf_token: 'fixture' })
      posts.push([url, JSON.parse(String(init?.body))])
      return Response.json(valid)
    })
    const row = selectSimulationPackRow([first, second], second.dir)
    assert.ok(row && reviewablePackRow(row))
    const result = await validateGuardPack(row.pack_id, row.pack_version)
    const review = createGuardPackReview(row, result)
    assert.ok(review)
    await simulateGuardPack(row.pack_id, row.pack_version, 'fixture sample')
    await activateGuardPack(review.packId, review.version, undefined, review.manifestSha256, 7)
    assert.deepEqual(posts, [
      ['/api/guard-packs/validate', { pack_id: 'ru', version: '2' }],
      ['/api/guard-packs/simulate', { pack_id: 'ru', version: '2', sample: 'fixture sample' }],
      ['/api/guard-packs/activate', { pack_id: 'ru', version: '2', expected_manifest_sha256: manifestSha256, expected_revision: 7 }],
    ])
  })

  it('marks only the exact revision of a single durable active pack', () => {
    const other = { dir: 'other/versions/2', pack_id: 'other', pack_version: '2' }
    const rows = [first, second, mismatched, other]
    assert.deepEqual(rows.filter(row => isActivePackRow(row, 'ru@2')), [second])
    assert.deepEqual(rows.filter(row => isActivePackRow(row, 'ru@1')), [first])
    assert.deepEqual(rows.filter(row => isActivePackRow(row, 'ru@2,other@2')), [])
  })
})

describe('signed guard pack activation review', () => {
  const identity = { pack_id: 'alpha', pack_version: '2.0' }
  const unsignedRow = { dir: 'alpha', ...identity }
  const signedRow = { ...unsignedRow, signature_declared: true }
  const digest = 'd'.repeat(64)
  const valid = { status: 'valid', ...identity, digest, manifest_sha256: manifestSha256 }
  const scenarios = [
    { ev_id: 'EV-A01', state: 'covered', reason: '' },
    { ev_id: 'EV-A02', state: 'unknown', reason: '' },
    { ev_id: 'EV-A03', state: 'partial', reason: 'é'.repeat(128) },
    { ev_id: 'EV-A04', state: 'not_covered', reason: 'x' },
    { ev_id: 'EV-A05', state: 'covered', reason: '' },
    { ev_id: 'EV-A06', state: 'covered', reason: '' },
    { ev_id: 'EV-A07', state: 'covered', reason: '' },
    { ev_id: 'EV-A08', state: 'covered', reason: '' },
  ]
  const coverage = { ...identity, digest, key_id: '!', scenarios }
  const reviewWithCoverage = (signed_coverage: unknown) => {
    const result = { ...valid, signed_coverage }
    return createGuardPackReview(signedRow, result)
  }

  it('requires validation coverage only for inventory that declares a signature', () => {
    const signedResult = { ...valid, signed_coverage: coverage }
    const inventoryWithCoverage = { ...signedRow, signed_coverage: coverage }
    const review = createGuardPackReview(signedRow, signedResult)
    assert.ok(review)
    assert.equal(reviewForRow(unsignedRow, review), null)
    assert.equal(reviewForRow(signedRow, review), review)
    assert.equal(simulationInvalidatesReview(review, 'alpha', '2.0', manifestSha256, digest), false)
    assert.equal(simulationInvalidatesReview(review, 'alpha', '2.0', manifestSha256, '1'.repeat(64)), true)
    assert.equal(createGuardPackReview(signedRow, valid), null)
    assert.equal(reviewWithCoverage(null), null)
    assert.equal(createGuardPackReview(inventoryWithCoverage, valid), null)
    for (const row of [unsignedRow, { ...unsignedRow, signature_declared: false }]) {
      assert.ok(createGuardPackReview(row, valid))
      assert.equal(createGuardPackReview(row, signedResult), null)
    }
  })

  it('binds coverage to the validated pack identity and canonical digest', () => {
    assert.equal(reviewWithCoverage({ ...coverage, pack_id: 'beta' }), null)
    assert.equal(reviewWithCoverage({ ...coverage, pack_version: '2.1' }), null)
    assert.equal(reviewWithCoverage({ ...coverage, digest: 'e'.repeat(64) }), null)
    const missingDigest = { ...valid, digest: undefined, signed_coverage: coverage }
    assert.equal(createGuardPackReview(signedRow, missingDigest), null)
    for (const invalidDigest of [digest.toUpperCase(), 'z'.repeat(64), digest.slice(1), `${digest}\n`]) {
      const result = { ...valid, digest: invalidDigest, signed_coverage: { ...coverage, digest: invalidDigest } }
      assert.equal(createGuardPackReview(signedRow, result), null, `matching digest ${JSON.stringify(invalidDigest)}`)
    }
  })

  it('requires exact coverage fields and a visible ASCII key ID', () => {
    assert.ok(reviewWithCoverage({ ...coverage, key_id: `!${'k'.repeat(126)}~` }))
    assert.equal(reviewWithCoverage({ ...identity, digest, scenarios }), null, 'missing key ID')
    assert.equal(reviewWithCoverage({ ...coverage, extra: true }), null, 'extra coverage field')
    for (const key_id of ['', 'k'.repeat(129), 'a b', 'a\n', 'é', '\x7f']) {
      assert.equal(reviewWithCoverage({ ...coverage, key_id }), null, `key ID ${JSON.stringify(key_id)}`)
    }
  })

  it('requires exactly EV-A01 through EV-A08 in order', () => {
    const [first, second, ...rest] = scenarios
    for (const [label, rows] of Object.entries({
      'missing row': scenarios.slice(0, 7),
      'null row': [null, second, ...rest],
      'missing rows': null,
      'extra row': [...scenarios, { ...first, ev_id: 'EV-A09' }],
      'wrong ID': [{ ...first, ev_id: 'EV-A00' }, second, ...rest],
      'duplicate ID': [first, first, ...rest],
      'swapped order': [second, first, ...rest],
      'extra field': [{ ...first, extra: true }, second, ...rest],
    })) {
      assert.equal(reviewWithCoverage({ ...coverage, scenarios: rows }), null, label)
    }
  })

  it('enforces state-specific reason rules and the UTF-8 byte limit', () => {
    const tail = scenarios.slice(1)
    for (const [label, fields] of Object.entries({
      'missing reason': { state: 'covered' },
      'non-string reason': { state: 'covered', reason: 0 },
      'reason for covered': { state: 'covered', reason: 'x' },
      'reason for unknown': { state: 'unknown', reason: 'x' },
      'empty partial reason': { state: 'partial', reason: '' },
      'empty not_covered reason': { state: 'not_covered', reason: '' },
      '257-byte reason': { state: 'partial', reason: `${'é'.repeat(128)}x` },
      'unrecognized state': { state: 'pending', reason: '' },
    })) {
      assert.equal(reviewWithCoverage({ ...coverage, scenarios: [{ ev_id: 'EV-A01', ...fields }, ...tail] }), null, label)
    }
  })
})

describe('durable identity parsing (gateway Cut semantics)', () => {
  it('splits at the FIRST @ (versions may contain @)', () => {
    assert.deepEqual(parseIdentityPart('alpha@1'), { packId: 'alpha', version: '1' })
    assert.deepEqual(parseIdentityPart('alpha@1@rc'), { packId: 'alpha', version: '1@rc' })
  })
  it('malformed parts are null, never guessed', () => {
    for (const bad of ['', '@', 'alpha@', '@1']) {
      assert.equal(parseIdentityPart(bad), null, `parseIdentityPart(${JSON.stringify(bad)})`)
    }
  })
  it('retains the active indicator for a legacy flat row', () => {
    const row = { dir: 'alpha', pack_id: 'alpha', pack_version: '1' }
    assert.equal(isActivePackRow(row, 'alpha@1'), true)
    for (const activeVersion of ['', 'core', 'alpha@2', 'alpha@1,beta@2', 'not-an-identity']) {
      assert.equal(isActivePackRow(row, activeVersion), false, activeVersion)
    }
  })
  it('durableVersionLabel names the built-in chain instead of a blank', () => {
    assert.equal(durableVersionLabel(''), 'core')
    assert.equal(durableVersionLabel('  '), 'core')
    assert.equal(durableVersionLabel('alpha@1'), 'alpha@1')
  })
})

describe('honest ApiError mapping', () => {
  // Mirrors transport.toApiError: the JSON body's `error` field becomes the
  // message text, exactly what the real ApiError carries.
  const apiErr = (status: number, body: string): unknown => {
    let message = `API error ${status}`
    try {
      const parsed = JSON.parse(body) as { error?: string }
      if (parsed?.error) message = `API error ${status}: ${parsed.error}`
    } catch { /* non-JSON body */ }
    return { status, body, message }
  }

  it('404 keeps the server text (unknown pack/version is not softened)', () => {
    const view = guardPackErrorView(apiErr(404, '{"error":"guard pack version not found: alpha@9"}'))
    assert.equal(view.kind, 'notFound')
    assert.match(view.serverMessage, /guard pack version not found/)
    assert.equal(view.conflict, undefined)
  })
  it('409 conflict envelope surfaces the LIVE durable state', () => {
    const view = guardPackErrorView(apiErr(409, '{"error":"conflict","current":{"active_version":"beta@2","previous_version":"core"}}'))
    assert.equal(view.kind, 'conflictState')
    assert.deepEqual(view.conflict, { active_version: 'beta@2', previous_version: 'core' })
  })
  it('409 without the envelope (verification failure) stays a plain conflict', () => {
    const view = guardPackErrorView(apiErr(409, '{"error":"guard pack failed verification: sha256 mismatch"}'))
    assert.equal(view.kind, 'conflict')
    assert.match(view.serverMessage, /sha256 mismatch/)
  })
  it('500/503 map to store failure / unwired, others to http', () => {
    assert.equal(guardPackErrorView(apiErr(500, '{}')).kind, 'storeFailure')
    assert.equal(guardPackErrorView(apiErr(503, '{}')).kind, 'unwired')
    assert.equal(guardPackErrorView(apiErr(400, '{}')).kind, 'http')
  })
  it('a non-ApiError still renders (honest text, never a silent success)', () => {
    const view = guardPackErrorView(new Error('network down'))
    assert.equal(view.kind, 'http')
    assert.match(view.serverMessage, /network down/)
  })
})

describe('audit journal client-side filter', () => {
  it('keeps only guard_pack entries, in order', () => {
    const entries = [
      { id: '1', action: 'update', resource: 'team_budget' },
      { id: '2', action: 'activate', resource: 'guard_pack', details: 'pack=alpha,version=1' },
      { id: '3', action: 'rollback', resource: 'guard_pack' },
      { id: '4', action: 'create', resource: 'api_key' },
    ]
    const kept = filterGuardPackJournal(entries as never[])
    assert.deepEqual(kept.map(e => e.id), ['2', '3'])
  })
})

describe('status normalization (no zero dates, no fabricated health)', () => {
  it('full body maps field-for-field', () => {
    const previousManifestSha256 = 'f'.repeat(64)
    const view = statusView({
      active_version: 'alpha@1', previous_version: 'alpha@2', revision: 7,
      active_manifest_sha256: manifestSha256, previous_manifest_sha256: previousManifestSha256,
      updated_by: 'root@x.test', updated_at: '2026-10-24T00:00:00Z',
      staged_version: 'beta@3',
      runtime: { active_pack_loadable: true, check: 'load check text' },
    })
    assert.deepEqual(view, {
      activeVersion: 'alpha@1', previousVersion: 'alpha@2', revision: 7,
      activeManifestSha256: manifestSha256, previousManifestSha256, activeUnpinned: false,
      updatedBy: 'root@x.test', updatedAt: '2026-10-24T00:00:00Z',
      stagedVersion: 'beta@3',
      activePackLoadable: true, loadError: null, check: 'load check text',
    })
  })
  it('shows neither proof nor an unpinned warning for fresh built-in state', () => {
    const view = statusView({ active_version: '', previous_version: 'core', revision: 0 })
    assert.equal(view.revision, 0)
    assert.equal(view.activeManifestSha256, null)
    assert.equal(view.previousManifestSha256, null)
    assert.equal(view.activeUnpinned, false)
  })
  it('marks legacy custom state without proof as unpinned', () => {
    for (const raw of [{ active_version: 'alpha@1,beta@2', revision: 0 }, { active_version: 'alpha@1' }]) {
      const view = statusView(raw)
      assert.equal(view.revision, raw.revision ?? null)
      assert.equal(view.activeManifestSha256, null)
      assert.equal(view.previousManifestSha256, null)
      assert.equal(view.activeUnpinned, true)
    }
  })
  it('keeps previous proof independently after rollback to built-in', () => {
    const view = statusView({
      active_version: 'core', previous_version: 'alpha@1', revision: 2,
      active_manifest_sha256: 'b'.repeat(64), previous_manifest_sha256: manifestSha256,
    })
    assert.equal(view.revision, 2)
    assert.equal(view.activeManifestSha256, null)
    assert.equal(view.previousManifestSha256, manifestSha256)
    assert.equal(view.activeUnpinned, false)
  })
  it('keeps durable active proof and runtime failure details independently', () => {
    const view = statusView({
      active_version: 'alpha@1', previous_version: 'core', revision: 3,
      active_manifest_sha256: manifestSha256,
      runtime: { active_pack_loadable: false, load_error: 'manifest mismatch', check: 'load check text' },
    })
    assert.equal(view.activeManifestSha256, manifestSha256)
    assert.equal(view.previousManifestSha256, null)
    assert.equal(view.activeUnpinned, false)
    assert.equal(view.activePackLoadable, false)
    assert.equal(view.loadError, 'manifest mismatch')
    assert.equal(view.check, 'load check text')
  })
  it('rejects malformed proof for either version', () => {
    for (const hash of [undefined, null, 123, '', manifestSha256.toUpperCase(), manifestSha256.slice(1), `${manifestSha256}\n`, 'z'.repeat(64)]) {
      const view = statusView({
        active_version: 'alpha@1', previous_version: 'beta@2', revision: 3,
        active_manifest_sha256: hash, previous_manifest_sha256: hash,
      })
      assert.equal(view.revision, 3)
      assert.equal(view.activeManifestSha256, null)
      assert.equal(view.previousManifestSha256, null)
      assert.equal(view.activeUnpinned, true)
    }
  })
  it('retains the largest exact revision', () => {
    assert.equal(statusView({ revision: Number.MAX_SAFE_INTEGER }).revision, Number.MAX_SAFE_INTEGER)
  })
  it('keeps unknown revisions distinct from an observed zero and never claims pinning', () => {
    for (const revision of [undefined, null, false, -1, 1.5, '2', NaN, Infinity, Number.MAX_SAFE_INTEGER + 1]) {
      const view = statusView({ active_version: 'alpha@1', revision, active_manifest_sha256: manifestSha256 })
      assert.equal(view.revision, null)
      assert.equal(view.activeManifestSha256, null)
      assert.equal(view.activeUnpinned, true)
    }
  })
  it('a missing updated_at is unknown (null), never a zero date', () => {
    assert.equal(statusView({ active_version: 'core', staged_version: '', runtime: { active_pack_loadable: true } }).updatedAt, null)
  })
  it('a degraded body is the honest unknown state (loadable=false)', () => {
    const view = statusView(null)
    assert.equal(view.revision, null)
    assert.equal(view.activePackLoadable, false)
    assert.equal(view.activeVersion, 'core')
    assert.equal(view.updatedBy, null)
    const partial = statusView({ active_version: 'alpha@1' })
    assert.equal(partial.activePackLoadable, false)
    assert.equal(partial.loadError, null)
  })
})

describe('pack row normalization (degraded list body never crashes the table)', () => {
  it('non-array → empty list', () => {
    assert.deepEqual(packRows(undefined), [])
    assert.deepEqual(packRows({}), [])
  })
  it('rows without a dir are dropped; rows with a dir keep their fields', () => {
    const rows = packRows([
      { dir: 'alpha', pack_id: 'alpha', pack_version: '1' },
      { pack_id: 'no-dir' },
      { dir: 'ghost', error: 'manifest.json not found' },
    ])
    assert.deepEqual(rows.map(r => r.dir), ['alpha', 'ghost'])
    assert.equal(rows[1]?.error, 'manifest.json not found')
  })
})
