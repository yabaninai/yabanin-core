// Delegation form model: the two drafts parse to exactly the wire inputs the
// server accepts and reject everything it would reject, naming the field.
// Bounds, the permission vocabulary and the role fixtures are transcribed
// from the Go sources and re-pinned here so a server change cannot drift
// past this model unnoticed.

import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'

import {
  DELEGATABLE_PERMISSIONS, DELEGATION_PERMISSION_OPTIONS, DELEGATION_STATE_LABEL_KEY, TTL_UNITS,
  MAX_DELEGATE_TTL_DAYS, MAX_DELEGATION_TTL_DAYS, MAX_DELEGATE_BUDGET_CENTS,
  canDelegatePermission, canRevokeDelegation, delegationState, delegationViewer,
  maxTtlAmount, parseBudgetCents, parseDelegateChildDraft, parseDelegationIssueDraft, parseTtlSeconds,
} from './agentDelegationModel.ts'
import { MAX_DELEGATE_TTL_SECONDS, MAX_DELEGATION_TTL_SECONDS } from '../../api/agentKeys.ts'

const here = dirname(fileURLToPath(import.meta.url))
const serverSource = (rel: string): string => readFileSync(join(here, '../../../../../', rel), 'utf8')

const DAY = 86_400
const HOUR = 3_600
const MINUTE = 60

// A draft field by field, so each case below reads as the form it types.
function ttl(amount: string, unit: 'minutes' | 'hours' | 'days' = 'days'): object {
  return { amount, unit }
}

// ── Server-constant source pins ────────────────────────────────────────────

function permissionValue(identifier: string): string {
  const m = serverSource('pkg/adminstore/permissions.go')
    .match(new RegExp(`\\b${identifier}\\s+Permission\\s*=\\s*"([a-z_.]+)"`))
  assert.ok(m, `${identifier} is still a declared permission`)
  return m[1]
}

test('the delegate TTL bound matches the server handler constant (90 days)', () => {
  const src = serverSource('services/admin/handlers/agentkeys.go')
  const m = src.match(/const maxTTLSeconds = int64\((\d+) \* 24 \* 3600\)/)
  assert.ok(m, 'the server still states its delegate TTL bound')
  assert.equal(Number(m[1]), MAX_DELEGATE_TTL_DAYS)
  assert.equal(MAX_DELEGATE_TTL_SECONDS, Number(m[1]) * 24 * 3600, 'the seconds bound is the same bound')
})

test('the delegation TTL bound matches adminstore.MaxPrincipalDelegationTTL (30 days)', () => {
  const src = serverSource('pkg/adminstore/delegations.go')
  const m = src.match(/MaxPrincipalDelegationTTL = (\d+) \* 24 \* time\.Hour/)
  assert.ok(m, 'the server still states its delegation TTL bound')
  assert.equal(Number(m[1]), MAX_DELEGATION_TTL_DAYS)
  assert.equal(MAX_DELEGATION_TTL_SECONDS, Number(m[1]) * 24 * 3600)
})

test('the server counts both TTLs in seconds with no day granularity, and its own examples are sub-day', () => {
  // The wire fields are raw seconds on both routes: a whole-days form could
  // not express the server's own one-hour example.
  const keys = serverSource('services/admin/handlers/agentkeys.go')
  assert.match(keys, /TTLSeconds\s+int64\s+`json:"ttl"` \/\/ seconds \(raw number, not a Go duration string\)/)
  assert.match(keys, /if req\.TTLSeconds <= 0 \{/, 'the only lower bound is "positive"')
  assert.match(serverSource('pkg/adminstore/delegations.go') + serverSource('services/admin/handlers/delegations.go'), /TTLSeconds\s+int64\s+`json:"ttl_seconds"`/)
  assert.match(
    serverSource('services/admin/handlers/agentkeys_test.go'),
    /"name":"child-b","ttl":3600,"budget_caps":2500/,
    'the server happy path still mints a one-hour child key',
  )
  assert.match(keys, /time\.Duration\(req\.TTLSeconds\) \* time\.Second/)
})

test('the delegatable vocabulary is the server\'s, identifier for value', () => {
  const block = serverSource('pkg/adminstore/delegations.go')
    .match(/func DelegatablePermissions\(\) \[\]Permission \{\s*return \[\]Permission\{([^}]*)\}/)?.[1]
  assert.ok(block, 'the server still declares DelegatablePermissions')
  const identifiers = [...block.matchAll(/Perm\w+/g)].map(m => m[0])
  assert.equal(new Set(identifiers).size, identifiers.length, 'no permission is listed twice')
  assert.deepEqual(identifiers.map(permissionValue).sort(), [...DELEGATABLE_PERMISSIONS].sort())
  assert.deepEqual(DELEGATION_PERMISSION_OPTIONS.map(o => o.value).sort(), [...DELEGATABLE_PERMISSIONS].sort())
})

test('requests.read_originals is never delegatable and is never offered by the checklist', () => {
  const block = serverSource('pkg/adminstore/delegations.go')
    .match(/func DelegatablePermissions\(\) \[\]Permission \{\s*return \[\]Permission\{([^}]*)\}/)?.[1] ?? ''
  assert.equal(block.includes('PermRequestsReadOriginals'), false)
  assert.equal(DELEGATABLE_PERMISSIONS.some(p => p === permissionValue('PermRequestsReadOriginals')), false)
})

test('every dynamic delegation label key resolves to a string in en.json', () => {
  const en = JSON.parse(readFileSync(join(here, '../../i18n/en.json'), 'utf8')) as Record<string, unknown>
  const resolve = (key: string): unknown => key.split('.').reduce<unknown>((node, part) => (node as Record<string, unknown>)?.[part], en)
  for (const opt of DELEGATION_PERMISSION_OPTIONS) assert.equal(typeof resolve(opt.labelKey), 'string', opt.labelKey)
  for (const key of Object.values(DELEGATION_STATE_LABEL_KEY)) assert.equal(typeof resolve(key), 'string', key)
})

test('the server gates revoke on grantor-or-root and issue on the caller\'s role — the rules the viewer helpers mirror', () => {
  const handlers = serverSource('services/admin/handlers/delegations.go')
  assert.match(handlers, /if !isRoot\(r\) && target\.GrantorID != requestUserID\(r\) \{/)
  assert.match(handlers, /adminstore\.RoleHas\(string\(role\), adminstore\.Permission\(p\)\)/)
  // /api/me reports org permissions through the same RoleHas, which is what
  // lets the checklist mirror the server's issue gate.
  assert.match(serverSource('services/admin/handlers/me.go'), /adminstore\.RoleHas\(string\(role\), p\)/)
})

// ── TTL: a whole amount in one unit (shared by both forms) ────────────────

test('TTL units are the closed minutes/hours/days set, each with a label in en.json', () => {
  assert.deepEqual(TTL_UNITS.map(u => u.value), ['minutes', 'hours', 'days'])
  const en = JSON.parse(readFileSync(join(here, '../../i18n/en.json'), 'utf8')) as Record<string, unknown>
  const resolve = (key: string): unknown => key.split('.').reduce<unknown>((node, part) => (node as Record<string, unknown>)?.[part], en)
  for (const unit of TTL_UNITS) assert.equal(typeof resolve(unit.labelKey), 'string', unit.labelKey)
})

test('a whole amount in a unit converts to the exact seconds, sub-day included', () => {
  assert.equal(parseTtlSeconds('1', 'hours', MAX_DELEGATE_TTL_SECONDS), HOUR, 'one hour is ttl 3600')
  assert.equal(parseTtlSeconds('30', 'minutes', MAX_DELEGATE_TTL_SECONDS), 30 * MINUTE)
  assert.equal(parseTtlSeconds('45', 'days', MAX_DELEGATE_TTL_SECONDS), 45 * DAY)
  assert.equal(parseTtlSeconds(' 7 ', 'hours', MAX_DELEGATE_TTL_SECONDS), 7 * HOUR, 'surrounding space is trimmed')
  assert.equal(parseTtlSeconds('007', 'minutes', MAX_DELEGATE_TTL_SECONDS), 7 * MINUTE)
})

test('TTL amounts the server would reject are rejected client-side too, naming the field', () => {
  for (const bad of ['', '0', '0.5', '1.5', '-1', '1e3', 'abc', '1 000']) {
    assert.equal(parseTtlSeconds(bad, 'hours', MAX_DELEGATE_TTL_SECONDS), null, `"${bad}" hours must be rejected`)
  }
  // Beyond each bound, in each unit — and the exact bound is accepted.
  const over: Array<[string, 'minutes' | 'hours' | 'days', number]> = [
    ['91', 'days', MAX_DELEGATE_TTL_SECONDS], ['2161', 'hours', MAX_DELEGATE_TTL_SECONDS], ['129601', 'minutes', MAX_DELEGATE_TTL_SECONDS],
    ['31', 'days', MAX_DELEGATION_TTL_SECONDS], ['721', 'hours', MAX_DELEGATION_TTL_SECONDS], ['43201', 'minutes', MAX_DELEGATION_TTL_SECONDS],
  ]
  for (const [amount, unit, max] of over) {
    assert.equal(parseTtlSeconds(amount, unit, max), null, `${amount} ${unit} is beyond the bound`)
    assert.equal(parseTtlSeconds(String(maxTtlAmount(unit, max)), unit, max), max, `the exact bound in ${unit} is accepted`)
  }
  // A number too large for the wire at all (a 400-digit amount) is invalid, never Infinity.
  assert.equal(parseTtlSeconds('9'.repeat(400), 'days', MAX_DELEGATE_TTL_SECONDS), null)
})

test('maxTtlAmount is the largest whole amount a unit holds under each bound', () => {
  assert.deepEqual(
    TTL_UNITS.map(u => maxTtlAmount(u.value, MAX_DELEGATE_TTL_SECONDS)),
    [90 * 24 * 60, 90 * 24, 90],
  )
  assert.deepEqual(
    TTL_UNITS.map(u => maxTtlAmount(u.value, MAX_DELEGATION_TTL_SECONDS)),
    [30 * 24 * 60, 30 * 24, 30],
  )
})

// ── Child-key delegate draft (POST /api/agent-keys/delegate) ───────────────

test('a valid delegate draft trims and converts to the wire input', () => {
  const parsed = parseDelegateChildDraft({
    name: '  child-etl ', ttl: ttl('30'), budget: '5.50', grants: ' search, web ',
  })
  assert.deepEqual(parsed, {
    ok: true,
    value: { name: 'child-etl', ttlSeconds: 30 * DAY, budgetCents: 550, mcpGrants: ['search', 'web'] },
  })
})

test('a one-hour child key is a valid delegate draft: ttl is 3600 seconds on the wire', () => {
  const parsed = parseDelegateChildDraft({ name: 'ci-runner', ttl: ttl('1', 'hours'), budget: '', grants: '' })
  assert.ok(parsed.ok)
  assert.equal(parsed.value.ttlSeconds, 3600)
  const minutes = parseDelegateChildDraft({ name: 'ci-runner', ttl: ttl('90', 'minutes'), budget: '', grants: '' })
  assert.ok(minutes.ok)
  assert.equal(minutes.value.ttlSeconds, 5400)
})

test('a blank budget stays unset (budget_caps is never sent as 0 or null)', () => {
  for (const blank of ['', '   ']) {
    const parsed = parseDelegateChildDraft({ name: 'child', ttl: ttl('1'), budget: blank, grants: '' })
    assert.ok(parsed.ok)
    assert.equal(parsed.value.budgetCents, undefined)
    assert.deepEqual(parsed.value.mcpGrants, [])
  }
})

test('decimal comma budgets still convert (5,50 → 550 cents)', () => {
  const parsed = parseDelegateChildDraft({ name: 'child', ttl: ttl('7'), budget: '5,50', grants: '' })
  assert.ok(parsed.ok)
  assert.equal(parsed.value.budgetCents, 550)
})

test('a blank child name is rejected naming the field', () => {
  assert.deepEqual(
    parseDelegateChildDraft({ name: '   ', ttl: ttl('30'), budget: '', grants: '' }),
    { ok: false, field: 'name', reason: 'required' },
  )
})

test('delegate TTLs the server would reject are rejected naming the field', () => {
  for (const bad of ['', '0', '-1', '91', '1.5', 'abc', '1e1']) {
    assert.deepEqual(
      parseDelegateChildDraft({ name: 'child', ttl: ttl(bad), budget: '', grants: '' }),
      { ok: false, field: 'ttl', reason: 'invalid' },
      `ttl "${bad}" days must be rejected`,
    )
  }
  // The exact server bound is accepted, not off-by-one — in every unit.
  for (const [amount, unit] of [['90', 'days'], ['2160', 'hours'], ['129600', 'minutes']] as const) {
    const edge = parseDelegateChildDraft({ name: 'child', ttl: ttl(amount, unit), budget: '', grants: '' })
    assert.ok(edge.ok, `${amount} ${unit}`)
    assert.equal(edge.value.ttlSeconds, 90 * DAY)
  }
})

// The legacy float budget path: parse with Number(), scale by 100, round.
// Kept so the case below can show what the money grammar prevents.
function legacyBudgetCents(text: string): number {
  return Math.round(Number(text.replace(',', '.')) * 100)
}

test('hazard reproduction: the float path turns an overflowing budget into JSON null, the cap-less shape', () => {
  // JSON carries a non-finite number as null, and the server reads an absent
  // or null budget_caps as "no cap" — a cap-less child where an operator
  // typed a (nonsense) budget. The float path passes its own "positive"
  // check on the way, because 1e307 is finite and positive.
  const amount = Number('1e307')
  assert.equal(Number.isFinite(amount) && amount > 0, true, 'the old positivity check lets 1e307 through')
  const cents = legacyBudgetCents('1e307')
  assert.equal(cents < 1, false, 'the old zero check lets it through too')
  assert.equal(JSON.parse(JSON.stringify({ budget_caps: cents })).budget_caps, null, 'the wire body says: no cap')
})

test('an overflowing, huge or non-finite budget is rejected naming the field — never sent as a cap-less null', () => {
  const bad = ['1e307', '1e15', '1e309', 'Infinity', '-Infinity', 'NaN', '9'.repeat(20), '90071992547409.92']
  for (const budget of bad) {
    assert.deepEqual(
      parseDelegateChildDraft({ name: 'child', ttl: ttl('30'), budget, grants: '' }),
      { ok: false, field: 'budget', reason: 'invalid' },
      `budget "${budget}" must be rejected`,
    )
  }
})

test('the largest exactly representable cap is accepted and one cent beyond it is refused', () => {
  assert.equal(MAX_DELEGATE_BUDGET_CENTS, Number.MAX_SAFE_INTEGER)
  const exact = parseBudgetCents('90071992547409.91')
  assert.deepEqual(exact, { ok: true, value: MAX_DELEGATE_BUDGET_CENTS })
  assert.deepEqual(parseBudgetCents('90071992547409.92'), { ok: false, field: 'budget', reason: 'invalid' })
})

test('non-positive, malformed and sub-cent budgets are rejected naming the field (nothing is rounded)', () => {
  // The server rejects budget_caps <= 0; a positive amount below one cent
  // has no exact cents; a third decimal, an exponent, a sign or a thousands
  // separator is not the money grammar at all.
  for (const bad of ['0', '0.00', '0.0', '-3', 'abc', '0.001', '0.005', '0.004', '1.005', '25.505', '1e2', '1E2', '+5', '0x10', '1,000.50', '5.5.5', '1.2,3', '5.', '1 000', '.']) {
    assert.deepEqual(parseBudgetCents(bad), { ok: false, field: 'budget', reason: 'invalid' }, `budget "${bad}" must be rejected`)
  }
  // One cent is the smallest cap the server accepts.
  assert.deepEqual(parseBudgetCents('0.01'), { ok: true, value: 1 })
})

test('budgets convert by whole-number arithmetic, exactly, in every accepted spelling', () => {
  const cases: Array<[string, number]> = [
    ['25.50', 2550], ['25.5', 2550], ['25', 2500], ['5,50', 550], ['0.01', 1], ['0.1', 10],
    ['.5', 50], [',5', 50], [' 7.25 ', 725], ['0.29', 29], ['1.01', 101], ['19.99', 1999],
  ]
  for (const [text, cents] of cases) {
    assert.deepEqual(parseBudgetCents(text), { ok: true, value: cents }, text)
  }
  assert.deepEqual(parseBudgetCents(''), { ok: true, value: undefined }, 'blank stays unset')
})

// ── Principal-delegation issue draft (POST /api/agent-keys/{id}/delegations) ──

test('a valid delegation draft converts days to ttl_seconds and keeps the subject type', () => {
  const parsed = parseDelegationIssueDraft({
    permissions: ['analytics.read', 'audit.read'], ttl: ttl('14'), subjectType: 'ci',
  })
  assert.deepEqual(parsed, {
    ok: true,
    value: { permissions: ['analytics.read', 'audit.read'], ttlSeconds: 14 * DAY, subjectType: 'ci' },
  })
})

test('a one-hour delegation is a valid draft: ttl_seconds is 3600 on the wire', () => {
  const parsed = parseDelegationIssueDraft({ permissions: ['audit.read'], ttl: ttl('1', 'hours'), subjectType: 'agent' })
  assert.deepEqual(parsed, { ok: true, value: { permissions: ['audit.read'], ttlSeconds: 3600, subjectType: 'agent' } })
})

test('a delegation draft with no permissions is rejected naming the field', () => {
  for (const empty of [[], ['  ', '']]) {
    assert.deepEqual(
      parseDelegationIssueDraft({ permissions: empty, ttl: ttl('14'), subjectType: 'agent' }),
      { ok: false, field: 'permissions', reason: 'required' },
    )
  }
})

test('a permission the server would not delegate is rejected, never silently dropped', () => {
  for (const notDelegatable of ['requests.read_originals', 'keys.manage', 'analytics.writ']) {
    assert.deepEqual(
      parseDelegationIssueDraft({
        permissions: ['analytics.read', notDelegatable], ttl: ttl('14'), subjectType: 'agent',
      }),
      { ok: false, field: 'permissions', reason: 'invalid' },
      `"${notDelegatable}" must be rejected`,
    )
  }
})

test('delegation TTLs beyond the 30-day server bound are rejected naming the field', () => {
  const bad: Array<[string, 'minutes' | 'hours' | 'days']> = [
    ['', 'days'], ['0', 'days'], ['31', 'days'], ['365', 'days'], ['abc', 'days'], ['721', 'hours'], ['43201', 'minutes'],
  ]
  for (const [amount, unit] of bad) {
    assert.deepEqual(
      parseDelegationIssueDraft({ permissions: ['audit.read'], ttl: ttl(amount, unit), subjectType: 'agent' }),
      { ok: false, field: 'ttl', reason: 'invalid' },
      `ttl "${amount}" ${unit} must be rejected`,
    )
  }
  // The exact server bound is accepted, not off-by-one, in every unit.
  for (const [amount, unit] of [['30', 'days'], ['720', 'hours'], ['43200', 'minutes']] as const) {
    const edge = parseDelegationIssueDraft({ permissions: ['audit.read'], ttl: ttl(amount, unit), subjectType: 'agent' })
    assert.ok(edge.ok, `${amount} ${unit}`)
    assert.equal(edge.value.ttlSeconds, 30 * DAY)
  }
})

test('an unknown subject type is rejected, never silently defaulted', () => {
  assert.deepEqual(
    parseDelegationIssueDraft({ permissions: ['audit.read'], ttl: ttl('14'), subjectType: 'robot' }),
    { ok: false, field: 'subjectType', reason: 'invalid' },
  )
})

// ── Chain row state ────────────────────────────────────────────────────────

test('delegationState separates live, expired, and revoked rows (deterministic now)', () => {
  const now = Date.parse('2026-11-30T12:00:00Z')
  assert.equal(delegationState({ expires_at: '2026-12-14T00:00:00Z' }, now), 'live', 'a live row carries no revoked_at')
  assert.equal(delegationState({ revoked_at: '2026-11-29T00:00:00Z', expires_at: '2026-12-14T00:00:00Z' }, now), 'revoked')
  assert.equal(delegationState({ expires_at: '2026-11-30T11:00:00Z' }, now), 'expired')
  // A revoked row reads as revoked even when also past expiry — revocation is
  // the operator-visible fact.
  assert.equal(delegationState({ revoked_at: '2026-11-01T00:00:00Z', expires_at: '2026-11-02T00:00:00Z' }, now), 'revoked')
  // An unreadable or absent expiry is not guessed as expiry.
  assert.equal(delegationState({ expires_at: null }, now), 'live')
  assert.equal(delegationState({ expires_at: 'not-a-date' }, now), 'live')
  assert.equal(delegationState({ expires_at: '2026-11-30T12:00:00Z' }, now), 'expired', 'expiry at the instant of now is expired')
})

// ── Viewer gates (mirrors of the server's revoke and issue rules) ──────────

// Delegatable permissions held by each built-in role that carries
// agent_keys.manage, transcribed from adminstore.rolePermissions.
const ORG_ADMIN = ['analytics.read', 'requests.read', 'lineage.read', 'audit.read']
const OPERATOR = ['analytics.read', 'requests.read', 'lineage.read']

test('the role fixtures match the server role matrix (delegatable subset only)', () => {
  const src = serverSource('pkg/adminstore/permissions.go')
  const delegatable = new Set<string>(DELEGATABLE_PERMISSIONS)
  const heldBy = (role: string): string[] => {
    const m = src.match(new RegExp(`string\\(Role${role}\\):\\s*permSet\\(([^)]*)\\)`))
    assert.ok(m, `the server still declares the ${role} role`)
    return [...m[1].matchAll(/Perm\w+/g)].map(x => permissionValue(x[0])).filter(p => delegatable.has(p)).sort()
  }
  assert.deepEqual(heldBy('OrgAdmin'), [...ORG_ADMIN].sort())
  assert.deepEqual(heldBy('Operator'), [...OPERATOR].sort())
  // No built-in role holds requests.read_payloads: only root can delegate it.
  assert.equal(heldBy('OrgAdmin').includes('requests.read_payloads'), false)
  assert.equal(heldBy('Operator').includes('requests.read_payloads'), false)
})

test('delegationViewer reports /api/me as the server-gate inputs, unknown when the payload is absent', () => {
  assert.deepEqual(delegationViewer(null, 'org-43'), { id: null, isRoot: false, orgPermissions: null })
  assert.deepEqual(
    delegationViewer({ id: 'root-1', is_root: true, organizations: [] }, 'org-43'),
    { id: 'root-1', isRoot: true, orgPermissions: [] },
  )
  assert.deepEqual(
    delegationViewer({
      id: 'user-7', is_root: false,
      organizations: [{ id: 'org-1', permissions: ['audit.read'] }, { id: 'org-43', permissions: ORG_ADMIN }],
    }, 'org-43'),
    { id: 'user-7', isRoot: false, orgPermissions: ORG_ADMIN },
  )
  // A known identity without a membership on this org holds nothing here.
  assert.deepEqual(
    delegationViewer({ id: 'user-7', is_root: false, organizations: [{ id: 'org-1', permissions: ORG_ADMIN }] }, 'org-43'),
    { id: 'user-7', isRoot: false, orgPermissions: [] },
  )
})

test('canDelegatePermission offers exactly what the viewer\'s role holds; root and unknown stay open', () => {
  const admin = { id: 'user-7', isRoot: false, orgPermissions: ORG_ADMIN }
  const operator = { id: 'op-1', isRoot: false, orgPermissions: OPERATOR }
  assert.equal(canDelegatePermission('analytics.read', admin), true)
  assert.equal(canDelegatePermission('requests.read_payloads', admin), false, 'org_admin does not hold payload reads')
  assert.equal(canDelegatePermission('audit.read', operator), false, 'operator does not hold audit reads')
  assert.equal(canDelegatePermission('requests.read_payloads', { ...admin, isRoot: true }), true)
  assert.equal(canDelegatePermission('audit.read', { id: null, isRoot: false, orgPermissions: null }), true, 'unknown rights are not denial')
  assert.equal(canDelegatePermission('analytics.read', { id: 'user-7', isRoot: false, orgPermissions: [] }), false, 'no membership, nothing held')
})

test('canRevokeDelegation allows the grantor and the platform root only; unknown identity stays open', () => {
  const row = { grantor_id: 'user-7' }
  assert.equal(canRevokeDelegation(row, { id: 'user-7', isRoot: false, orgPermissions: ORG_ADMIN }), true, 'the grantor')
  assert.equal(canRevokeDelegation(row, { id: 'user-8', isRoot: false, orgPermissions: ORG_ADMIN }), false, 'another org admin is refused by the server')
  assert.equal(canRevokeDelegation(row, { id: 'root-1', isRoot: true, orgPermissions: [] }), true, 'the platform root')
  assert.equal(canRevokeDelegation(row, { id: null, isRoot: false, orgPermissions: null }), true, 'unknown identity is not denial')
})
