import test from 'node:test'
import assert from 'node:assert/strict'
import type { OrgPolicyPack } from '../../api/orgSettings.ts'
import { canDisablePack, packAddState, packRecordMatches } from './policyPackState.ts'

const org = 'aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee'
const otherOrg = 'bbbbbbbb-bbbb-4ccc-8ddd-eeeeeeeeeeee'
const row: Readonly<OrgPolicyPack> = Object.freeze({
  id: 'record-1', org_id: org, region: 'SG', pack_id: 'pack-1',
  enabled: true, version: 2, updated_at: '2026-01-01T00:00:00Z',
})
const rows: readonly OrgPolicyPack[] = Object.freeze([row])

test('add is unavailable for a blank organization', () => {
  assert.equal(packAddState('  ', rows, false, '', 'SG'), 'unavailable')
})

test('add is unavailable while loading', () => {
  assert.equal(packAddState(org, rows, true, '', 'SG'), 'unavailable')
})

test('add is unavailable on an error', () => {
  assert.equal(packAddState(org, rows, false, 'failed', 'SG'), 'unavailable')
})

test('add is unavailable when the list is absent', () => {
  assert.equal(packAddState(org, null, false, '', 'SG'), 'unavailable')
})

test('add is unavailable for a blank target region', () => {
  assert.equal(packAddState(org, rows, false, '', '  '), 'unavailable')
})

test('add rejects a list containing another organization even after a match', () => {
  assert.equal(packAddState(org, [row, { ...row, org_id: otherOrg }], false, '', 'SG'), 'unavailable')
})

test('add rejects an explicitly blank row organization', () => {
  assert.equal(packAddState(org, [{ ...row, org_id: '' }], false, '', 'SG'), 'unavailable')
})

test('add rejects a blank row region', () => {
  assert.equal(packAddState(org, [{ ...row, region: '  ' }], false, '', 'SG'), 'unavailable')
})

test('add rejects a missing row region', () => {
  const missingRegion = { ...row, region: undefined } as unknown as OrgPolicyPack
  assert.equal(packAddState(org, [missingRegion], false, '', 'SG'), 'unavailable')
})

test('add matches regions case-insensitively after trimming', () => {
  assert.equal(packAddState(org, [{ ...row, region: ' sg ' }], false, '', ' SG '), 'exists')
})

test('add accepts organization UUID case differences', () => {
  assert.equal(packAddState(org.toUpperCase(), rows, false, '', 'SG'), 'exists')
})

test('add accepts legacy rows without organization IDs', () => {
  assert.equal(packAddState(org, [{ ...row, org_id: undefined }], false, '', 'SG'), 'exists')
})

test('add detects an existing region regardless of pack ID', () => {
  assert.equal(packAddState(org, [{ ...row, pack_id: '' }], false, '', 'SG'), 'exists')
})

test('add is ready for a disabled matching region', () => {
  assert.equal(packAddState(org, [{ ...row, enabled: false }], false, '', 'SG'), 'ready')
})

test('add is ready when only another region is active', () => {
  assert.equal(packAddState(org, rows, false, '', 'IN'), 'ready')
})

test('add is ready for an empty list', () => {
  assert.equal(packAddState(org, [], false, '', 'SG'), 'ready')
})

test('record matches the same active row', () => {
  assert.equal(packRecordMatches(org, row, rows), true)
})

test('record matches a legacy row without an organization ID', () => {
  const legacy = { ...row, org_id: undefined }
  assert.equal(packRecordMatches(org, legacy, [legacy]), true)
})

test('record matches organization UUID and region without case sensitivity', () => {
  assert.equal(packRecordMatches(org.toUpperCase(), { ...row, region: ' sg ' }, rows), true)
})

test('record matches when version and updated timestamp are both absent', () => {
  const legacy = { ...row, version: undefined, updated_at: undefined }
  assert.equal(packRecordMatches(org, legacy, [legacy]), true)
})

test('record does not match an absent list', () => {
  assert.equal(packRecordMatches(org, row, null), false)
})

test('record does not match a blank organization', () => {
  assert.equal(packRecordMatches(' ', row, rows), false)
})

test('record does not match a missing ID', () => {
  assert.equal(packRecordMatches(org, { ...row, id: undefined }, rows), false)
})

test('record does not match a blank ID', () => {
  assert.equal(packRecordMatches(org, { ...row, id: ' ' }, rows), false)
})

test('record does not match a blank pack ID', () => {
  assert.equal(packRecordMatches(org, { ...row, pack_id: ' ' }, rows), false)
})

test('record does not match a blank region', () => {
  assert.equal(packRecordMatches(org, { ...row, region: ' ' }, rows), false)
})

test('record does not match a different explicit organization', () => {
  assert.equal(packRecordMatches(org, { ...row, org_id: otherOrg }, rows), false)
})

test('record does not match a list entry from a different organization', () => {
  assert.equal(packRecordMatches(org, row, [{ ...row, org_id: otherOrg }]), false)
})

test('record does not match an explicitly blank organization ID', () => {
  assert.equal(packRecordMatches(org, { ...row, org_id: '' }, rows), false)
})

test('record does not match an empty list', () => {
  assert.equal(packRecordMatches(org, row, []), false)
})

test('record does not match an active entry in another region', () => {
  assert.equal(packRecordMatches(org, row, [{ ...row, region: 'IN' }]), false)
})

test('record does not match multiple active entries in its region', () => {
  assert.equal(packRecordMatches(org, row, [row, { ...row, id: 'record-2', region: ' sg ' }]), false)
})

test('record matches when another entry in its region is disabled', () => {
  assert.equal(packRecordMatches(org, row, [row, { ...row, id: 'record-2', enabled: false }]), true)
})

test('record does not match a different exact ID', () => {
  assert.equal(packRecordMatches(org, row, [{ ...row, id: 'RECORD-1' }]), false)
})

test('record does not match a different pack ID', () => {
  assert.equal(packRecordMatches(org, row, [{ ...row, pack_id: 'pack-2' }]), false)
})

test('record does not match a different version', () => {
  assert.equal(packRecordMatches(org, row, [{ ...row, version: 3 }]), false)
})

test('record does not match when only the list version is missing', () => {
  assert.equal(packRecordMatches(org, row, [{ ...row, version: undefined }]), false)
})

test('record does not match when only the selected version is missing', () => {
  assert.equal(packRecordMatches(org, { ...row, version: undefined }, rows), false)
})

test('record does not match a different update timestamp', () => {
  assert.equal(packRecordMatches(org, row, [{ ...row, updated_at: '2026-01-02T00:00:00Z' }]), false)
})

test('record does not match when only the list timestamp is missing', () => {
  assert.equal(packRecordMatches(org, row, [{ ...row, updated_at: undefined }]), false)
})

test('record does not match when only the selected timestamp is missing', () => {
  assert.equal(packRecordMatches(org, { ...row, updated_at: undefined }, rows), false)
})

test('record does not match when the selected row is disabled', () => {
  assert.equal(packRecordMatches(org, { ...row, enabled: false }, rows), false)
})

test('record does not match when the list row is disabled', () => {
  assert.equal(packRecordMatches(org, row, [{ ...row, enabled: false }]), false)
})

test('a row with no update timestamp cannot be disabled', () => {
  const incomplete = { ...row, updated_at: undefined }
  assert.equal(canDisablePack(org, incomplete, [incomplete]), false)
  assert.equal(canDisablePack(org, row, rows), true)
  assert.equal(canDisablePack(otherOrg, row, rows), false)
})
