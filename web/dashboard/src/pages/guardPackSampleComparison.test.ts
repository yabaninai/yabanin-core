import assert from 'node:assert/strict'
import { describe, it } from 'node:test'
import { decodeComparison } from '../api/guardPackComparisonJSON.ts'
import { compareGuardPackCoverage, compareGuardPackSample } from '../api/guardPacks.ts'
import { resetCsrf } from '../api/transport.ts'
import { confirmedSampleComparison, firstMatchDifference, sampleBoundaries } from './guardPackSampleComparison.ts'

const pins = {
  pack_id: 'test-pack',
  current: { version: '2', key_id: 'new', digest: 'a'.repeat(64), manifest_sha256: 'b'.repeat(64) },
  previous: { version: '1', key_id: 'old', digest: 'c'.repeat(64), manifest_sha256: 'd'.repeat(64) },
}
const first = { rule_id: 'test:code', rule_version: '1.2', start_byte: 1, end_byte: 5 }
const last = { rule_id: 'test:letter', rule_version: '3', start_byte: 6, end_byte: 8 }
const current = {
  pack_id: 'test-pack', pack_version: '2', key_id: 'new', digest: 'a'.repeat(64),
  matches: [first, last], at_finding_limit: false,
}
const previous = {
  pack_id: 'test-pack', pack_version: '1', key_id: 'old', digest: 'c'.repeat(64),
  matches: [first, last], at_finding_limit: false,
}
const report = { current, previous, matches_changed: false, comparison_at_limit: false }

function check(reply: unknown) {
  const boundaries = sampleBoundaries('A🌍 Ж')
  assert.ok(boundaries)
  return confirmedSampleComparison(reply, pins, boundaries)
}

describe('first returned match difference', () => {
  it('compares ordered rows by rule, version and both byte offsets', () => {
    assert.equal(firstMatchDifference([], []), -1)
    const reordered = { end_byte: 5, start_byte: 1, rule_version: '1.2', rule_id: 'test:code' }
    assert.equal(firstMatchDifference([first, last], [reordered, { ...last }]), -1)
    assert.equal(firstMatchDifference([first, last], [last, first]), 0)
    for (const change of [
      { rule_id: 'test:Code' }, { rule_version: '1.20' }, { start_byte: 0 }, { end_byte: 1 },
    ]) {
      const now = [first, last, { ...first, ...change }, last]
      assert.equal(firstMatchDifference(now, [first, last, first, first]), 2)
      assert.equal(firstMatchDifference(now, [first, last, first]), 2)
    }
  })

  it('uses the first missing position only after the entire common prefix matches', () => {
    assert.equal(firstMatchDifference([first], []), 0)
    assert.equal(firstMatchDifference([], [last]), 0)
    const prefix = Array(50).fill(first)
    assert.equal(firstMatchDifference(prefix, [...prefix, first]), 50)
    assert.equal(firstMatchDifference([...prefix, first, last], prefix), 50)
    assert.equal(firstMatchDifference([first, first, last], [first, last]), 1)
  })

  it('distinguishes the last returned match at the limit without extending the response shape', () => {
    const matches = Array(10_000).fill(first)
    const changed = matches.slice()
    changed[9_999] = last
    assert.equal(firstMatchDifference(matches, matches.slice()), -1)
    assert.equal(firstMatchDifference(changed, matches), 9_999)
    const reply = {
      current: { ...current, matches: changed, at_finding_limit: true },
      previous: { ...previous, matches, at_finding_limit: true },
      matches_changed: true, comparison_at_limit: true,
    }
    assert.deepEqual(check(reply), reply)
    assert.equal(check({ ...reply, matches_changed: false }), null)
    assert.equal(check({ ...reply, first_difference: 0 }), null)
  })
})

describe('signed pack sample comparison', () => {
  it('marks UTF-8 byte boundaries without splitting astral scalars', () => {
    assert.deepEqual(sampleBoundaries('A🌍 Ж'), Uint8Array.of(1, 1, 0, 0, 0, 1, 1, 0, 1))
    assert.deepEqual(sampleBoundaries(' \t\n'), Uint8Array.of(1, 1, 1, 1))
    assert.deepEqual(sampleBoundaries('\ud800\udc00\udbff\udfff'), Uint8Array.of(1, 0, 0, 0, 1, 0, 0, 0, 1))
    assert.deepEqual(sampleBoundaries('\ufffd'), Uint8Array.of(1, 0, 0, 1))
  })

  it('caps samples at 16,384 UTF-8 bytes, not UTF-16 code units', () => {
    const astral = '🌍'.repeat(4096)
    assert.equal(sampleBoundaries(astral)?.length, 16_385)
    assert.equal(sampleBoundaries('a'.repeat(16_384))?.length, 16_385)
    assert.equal(sampleBoundaries(astral + 'a'), null)
    assert.equal(sampleBoundaries('a'.repeat(16_385)), null)
  })

  it('rejects empty samples, NUL and unpaired surrogates even beside a valid pair', () => {
    for (const input of ['', '\0', 'ab\0cd', '\ud800', '\udfff', '\udfff\ud800', '\ud800🌍', '🌍\udfff']) {
      assert.equal(sampleBoundaries(input), null, JSON.stringify(input))
    }
  })

  it('keeps match order, multiplicity and zero-length evaluator spans independently of signer changes', () => {
    assert.deepEqual(check(structuredClone(report)), report)
    for (const matches of [
      [], [last, first], [first, first, last], [{ ...first, start_byte: 5 }, last],
      [{ ...first, rule_version: 'v:1' }, last], [first, { ...last, end_byte: 6 }],
      [first, { ...last, rule_id: 'test:other' }], [{ ...first, start_byte: 0 }, last],
    ]) {
      const reply = { ...report, current: { ...current, matches }, matches_changed: true }
      assert.deepEqual(check(reply), reply)
      assert.equal(check({ ...reply, matches_changed: false }), null)
    }
  })

  it('requires the exact flags and both complete reports', () => {
    for (const reply of [
      null, [], { current }, { ...report, extra: 1 }, { ...report, current: previous, previous: current },
      { ...report, matches_changed: true }, { ...report, matches_changed: 0 }, { ...report, comparison_at_limit: null },
      { ...report, comparison_at_limit: true },
    ]) assert.equal(check(reply), null)
  })

  it('distinguishes two empty results from two identical results at the cap', () => {
    for (const count of [0, 10_000]) {
      const shared = { matches: Array(count).fill(first), at_finding_limit: count === 10_000 }
      const pair = {
        current: { ...current, ...shared }, previous: { ...previous, ...shared },
        matches_changed: false, comparison_at_limit: count === 10_000,
      }
      assert.deepEqual(check(pair), pair)
      assert.equal(check({ ...pair, comparison_at_limit: !pair.comparison_at_limit }), null)
    }
  })

  for (const side of ['current', 'previous'] as const) {
    it(`rejects mismatched ${side} identity and unexpected fields`, () => {
      for (const patch of [
        { pack_id: 'alien' }, { pack_version: '9' }, { key_id: 'substitute' }, { digest: 'e'.repeat(64) },
        { raw_text: 'private' }, { matches: {} }, { matches: null }, { at_finding_limit: 0 }, { at_finding_limit: true },
      ]) assert.equal(check({ ...report, [side]: { ...report[side], ...patch } }), null)
    })

    it(`checks every ${side} range and rule token even when changes are expected`, () => {
      for (const patch of [
        { start_byte: 3 }, { end_byte: 4 }, { start_byte: -1 }, { end_byte: 9 }, { end_byte: 0 },
        { start_byte: 0.5 }, { end_byte: '5' }, { start_byte: null }, { rule_id: 'x'.repeat(129) },
        { rule_id: '' }, { rule_id: '<html>' }, { rule_version: 'a b' }, { rule_version: 1 }, { sample: 'private' },
      ]) {
        const matches = [{ ...first, ...patch }, last]
        assert.equal(check({ ...report, [side]: { ...report[side], matches }, matches_changed: true }), null)
      }
    })

    it(`validates the entire ${side} list at the exact cap, including off-screen entries`, () => {
      const matches = Array(10_000).fill(first)
      const capped = { ...report[side], matches, at_finding_limit: true }
      const reply = { ...report, [side]: capped, matches_changed: true, comparison_at_limit: true }
      assert.deepEqual(check(reply), reply)
      assert.equal(check({ ...reply, comparison_at_limit: false }), null)
      assert.equal(check({ ...reply, [side]: { ...capped, at_finding_limit: false } }), null)
      assert.equal(check({ ...reply, [side]: { ...capped, matches: [...matches, first] } }), null)
      matches[9_999] = { ...first, end_byte: 4 }
      assert.equal(check(reply), null)
    })
  }
})

describe('signed comparison response decoding', () => {
  it('handles punctuation inside JSON strings and rejects duplicate members even after unescaping', async () => {
    const valid = { previous: { reason: 'colon: "quoted" \\ : 🌍' }, current: [{ name: 'id:ok' }] }
    assert.deepEqual(await decodeComparison(Response.json(valid)), valid)
    for (const text of ['{"x":null,"x":1}', '{"x":[{"key":1,"k\\u0065y":2}]}', '{"current":{}}invalid']) {
      await assert.rejects(decodeComparison(new Response(text)), SyntaxError)
    }
    await assert.rejects(decodeComparison(new Response(Uint8Array.of(34, 0xff, 34))), TypeError)
  })

  it('stops reading an oversized stream even with a smaller advertised length', async () => {
    let cancelled = false
    const chunk = new Uint8Array(1024 * 1024).fill(32)
    const body = new ReadableStream({
      pull(controller) { controller.enqueue(chunk) },
      cancel() { cancelled = true },
    })
    await assert.rejects(decodeComparison(new Response(body, { headers: { 'content-length': '1' } })), RangeError)
    assert.equal(cancelled, true)
  })

  it('preserves exact sample bytes and decoding through a CSRF refresh, without adding a sample to coverage', async t => {
    let refreshes = 0
    const attempts: unknown[] = []
    t.after(resetCsrf)
    t.mock.method(globalThis, 'fetch', async (url: string, init: RequestInit) => {
      if (url === '/auth/csrf') return Response.json({ csrf_token: 'token-' + ++refreshes })
      attempts.push([url, new Headers(init.headers).get('X-CSRF-Token'), JSON.parse(String(init.body))])
      if (attempts.length === 1) return new Response('forbidden', { status: 403 })
      return new Response('{"ok":false,"ok":true}')
    })
    const body = { ...pins, sample: ' \nA🌍 Ж\t' }
    await assert.rejects(compareGuardPackSample(body), SyntaxError)
    await assert.rejects(compareGuardPackCoverage(pins), SyntaxError)
    assert.deepEqual(attempts, [
      ['/api/guard-packs/compare-sample', 'token-1', body],
      ['/api/guard-packs/compare-sample', 'token-2', body],
      ['/api/guard-packs/compare-coverage', 'token-2', pins],
    ])
  })
})
