import type { GuardPackComparisonRequest } from '../api/guardPacks.ts'
import { hasFields } from './guardPacksModel.ts'

const MAX_SAMPLE_BYTES = 16_384
const MATCH_LIMIT = 10_000

interface Match {
  rule_id: string
  rule_version: string
  start_byte: number
  end_byte: number
}

export interface SampleSide {
  pack_id: string
  pack_version: string
  key_id: string
  digest: string
  at_finding_limit: boolean
  matches: Match[]
}

export interface SampleComparison {
  current: SampleSide
  previous: SampleSide
  matches_changed: boolean
  comparison_at_limit: boolean
}

// Retain only valid UTF-8 boundaries for checking the reply after the field has been cleared.
export function sampleBoundaries(text: string): Uint8Array | null {
  if (!text || text.length > MAX_SAMPLE_BYTES || text.includes('\0')) return null
  // Unicode mode matches lone surrogates, not pairs; TextEncoder would replace lone surrogates.
  if (/[\uD800-\uDFFF]/u.test(text)) return null
  const bytes = new TextEncoder().encode(text)
  if (bytes.length > MAX_SAMPLE_BYTES) return null
  const boundaries = new Uint8Array(bytes.length + 1)
  for (let i = 0; i < bytes.length; i++) boundaries[i] = (bytes[i] & 0xc0) === 0x80 ? 0 : 1
  boundaries[bytes.length] = 1
  return boundaries
}

function atBoundary(index: unknown, boundaries: Uint8Array): index is number {
  return typeof index === 'number' && Number.isSafeInteger(index) && boundaries[index] === 1
}

function validToken(value: unknown): boolean {
  return typeof value === 'string' && /^[a-zA-Z0-9._:-]{1,128}$/.test(value)
}

function validMatch(value: unknown, boundaries: Uint8Array): boolean {
  if (!hasFields(value, ['rule_id', 'rule_version', 'start_byte', 'end_byte'])) return false
  return validToken(value.rule_id) && validToken(value.rule_version)
    && atBoundary(value.start_byte, boundaries) && atBoundary(value.end_byte, boundaries)
    && value.start_byte <= value.end_byte
}

function validSide(
  value: unknown, pack: string, pin: GuardPackComparisonRequest['current'], boundaries: Uint8Array,
): value is SampleSide {
  if (!hasFields(value, ['pack_id', 'pack_version', 'key_id', 'digest', 'at_finding_limit', 'matches'])) return false
  if (value.pack_id !== pack || value.pack_version !== pin.version || value.key_id !== pin.key_id || value.digest !== pin.digest) return false
  const rows = value.matches
  return Array.isArray(rows) && rows.length <= MATCH_LIMIT && value.at_finding_limit === (rows.length === MATCH_LIMIT)
    && Array.from(rows).every(row => validMatch(row, boundaries))
}

export function firstMatchDifference(current: Match[], previous: Match[]): number {
  const shared = Math.min(current.length, previous.length)
  for (let i = 0; i < shared; i++) {
    const row = current[i]
    const before = previous[i]
    if (row.rule_id !== before.rule_id || row.rule_version !== before.rule_version
      || row.start_byte !== before.start_byte || row.end_byte !== before.end_byte) return i
  }
  return current.length === previous.length ? -1 : shared
}

export function confirmedSampleComparison(
  value: unknown, pins: GuardPackComparisonRequest, boundaries: Uint8Array,
): SampleComparison | null {
  if (!hasFields(value, ['current', 'previous', 'matches_changed', 'comparison_at_limit'])) return null
  const { current, previous } = value
  if (!validSide(current, pins.pack_id, pins.current, boundaries)) return null
  if (!validSide(previous, pins.pack_id, pins.previous, boundaries)) return null
  const changed = firstMatchDifference(current.matches, previous.matches) >= 0
  const limited = current.at_finding_limit || previous.at_finding_limit
  if (value.matches_changed !== changed || value.comparison_at_limit !== limited) return null
  return { current, previous, matches_changed: changed, comparison_at_limit: limited }
}
