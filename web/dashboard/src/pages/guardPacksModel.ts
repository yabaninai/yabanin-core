// The audit endpoint has no resource filter. Restrict the local filter to the returned page.

import type { AuditLogEntry } from '../api/audit.ts'
import { isGuardPackRevision } from '../api/guardPackRequests.ts'
import type { GuardPackComparisonRequest, GuardPackCoverage, GuardPackFinding, GuardPackRow, GuardPackSimulation, GuardPackValidation } from '../api/guardPacks.ts'

export type { RequestOptions } from '../api/http.ts'

export { activateRequestBody, simulateRequestBody } from '../api/guardPackRequests.ts'

export interface GuardPackReview {
  dir: string
  packId: string
  version: string
  manifestSha256: string
  signedCoverage?: GuardPackCoverage
}

type ReviewResponse = Partial<Record<keyof GuardPackValidation, unknown>>

function nonEmptyString(value: unknown): value is string {
  return typeof value === 'string' && value.trim().length > 0
}

function isPackPathSegment(value: unknown): value is string {
  return nonEmptyString(value) && value !== '.' && value !== '..' && !/[\\/:]|\p{Cc}/u.test(value)
}

function hasPackRowIdentity({ dir, pack_id: packId, pack_version: version }: GuardPackRow): boolean {
  if (!isPackPathSegment(packId) || /[,@]/.test(packId) || !nonEmptyString(version) || version.includes(',')) return false
  return dir === packId || (isPackPathSegment(version) && version.trim() === version && dir === `${packId}/versions/${version}`)
}

export function reviewablePackRow(row: GuardPackRow): row is GuardPackRow & { pack_id: string; pack_version: string } {
  if (row.signature_declared !== undefined && typeof row.signature_declared !== 'boolean') return false
  return !row.error && hasPackRowIdentity(row)
}

export function selectSimulationPackRow(rows: GuardPackRow[], selectedDir: string): GuardPackRow | null {
  const healthy = rows.filter(reviewablePackRow)
  return healthy.find(row => row.dir === selectedDir) ?? healthy[0] ?? null
}

export function isManifestSha256(value: unknown): value is string {
  return typeof value === 'string' && value.length === 64 && /^[0-9a-f]{64}$/.test(value)
}

function hasPackDigests(value: ReviewResponse): value is ReviewResponse & Pick<GuardPackValidation, 'manifest_sha256' | 'digest'> {
  return isManifestSha256(value.manifest_sha256) && isManifestSha256(value.digest)
}

export function hasFields(value: unknown, fields: string[]): value is Record<string, unknown> {
  if (typeof value !== 'object' || value === null || Array.isArray(value)) return false
  const keys = Object.keys(value)
  return keys.length === fields.length && fields.every(field => keys.includes(field))
}

function validScenario(row: unknown, index: number): boolean {
  if (!hasFields(row, ['ev_id', 'state', 'reason']) || row.ev_id !== `EV-A0${index + 1}`) return false
  if (row.state === 'covered' || row.state === 'unknown') return row.reason === ''
  if (row.state !== 'partial' && row.state !== 'not_covered') return false
  return typeof row.reason === 'string' && row.reason.length > 0 && new TextEncoder().encode(row.reason).length <= 256
}

function matchesCoverage(value: unknown, result: ReviewResponse): value is GuardPackCoverage {
  if (!hasFields(value, ['pack_id', 'pack_version', 'digest', 'key_id', 'scenarios'])) return false
  if (value.pack_id !== result.pack_id || value.pack_version !== result.pack_version || value.digest !== result.digest) return false
  if (typeof value.key_id !== 'string' || !/^[!-~]{1,128}$/.test(value.key_id)) return false
  return Array.isArray(value.scenarios) && value.scenarios.length === 8 && Array.from(value.scenarios).every(validScenario)
}

export function createGuardPackReview(row: GuardPackRow, result: ReviewResponse | null | undefined): GuardPackReview | null {
  if (!reviewablePackRow(row) || result?.status !== 'valid') return null
  if (result.pack_id !== row.pack_id || result.pack_version !== row.pack_version) return null
  if (!hasPackDigests(result)) return null
  const review = { dir: row.dir, packId: row.pack_id, version: row.pack_version, manifestSha256: result.manifest_sha256 }
  if (row.signature_declared === true) {
    return matchesCoverage(result.signed_coverage, result) ? { ...review, signedCoverage: result.signed_coverage } : null
  }
  return 'signed_coverage' in result ? null : review
}

export function reviewForRow(row: GuardPackRow, review: GuardPackReview | undefined): GuardPackReview | null {
  if (!review || !reviewablePackRow(row)) return null
  if (review.dir !== row.dir || review.packId !== row.pack_id || review.version !== row.pack_version) return null
  if ((row.signature_declared === true) !== !!review.signedCoverage) return null
  return isManifestSha256(review.manifestSha256) ? review : null
}

export type SignedReview = GuardPackReview & { signedCoverage: GuardPackCoverage }

export function canCompare(current: SignedReview, previous: SignedReview): boolean {
  return current.packId === previous.packId && current.version !== previous.version
    && current.signedCoverage.digest !== previous.signedCoverage.digest
}

export function comparableReviews(reviews: (GuardPackReview | null)[]): SignedReview[] {
  const signed = reviews.filter((review): review is SignedReview => !!review?.signedCoverage)
  return signed.filter(current => signed.some(previous => canCompare(current, previous)))
}

function coveragePin({ version, manifestSha256, signedCoverage }: SignedReview) {
  return { version, manifest_sha256: manifestSha256, digest: signedCoverage.digest, key_id: signedCoverage.key_id }
}

export function comparisonRequest(current: SignedReview, previous: SignedReview): GuardPackComparisonRequest | null {
  if (!canCompare(current, previous)) return null
  return { pack_id: current.packId, current: coveragePin(current), previous: coveragePin(previous) }
}

function sameCoverage(value: unknown, expected: GuardPackCoverage): boolean {
  if (!matchesCoverage(value, expected) || value.key_id !== expected.key_id) return false
  return value.scenarios.every(({ state, reason }, i) =>
    state === expected.scenarios[i].state && reason === expected.scenarios[i].reason)
}

export function confirmedChanges(value: unknown, current: SignedReview, previous: SignedReview): string[] | null {
  if (!canCompare(current, previous) || !hasFields(value, ['current', 'previous', 'changed_scenarios'])) return null
  if (!sameCoverage(value.current, current.signedCoverage) || !sameCoverage(value.previous, previous.signedCoverage)) return null
  const changed = current.signedCoverage.scenarios.flatMap((row, i) => {
    const before = previous.signedCoverage.scenarios[i]
    return row.state !== before.state || row.reason !== before.reason ? [row.ev_id] : []
  })
  const ids = value.changed_scenarios
  if (!Array.isArray(ids) || ids.length !== changed.length) return null
  return changed.every((id, i) => id === ids[i]) ? changed : null
}

export function simulationInvalidatesReview(
  review: Pick<GuardPackReview, 'packId' | 'version' | 'signedCoverage'> & { manifestSha256?: string },
  packId: string,
  version: string,
  manifestSha256: unknown,
  digest?: string,
): boolean {
  if (review.packId !== packId || review.version !== version) return false
  if (review.signedCoverage && review.signedCoverage.digest !== digest) return true
  return review.manifestSha256 === undefined || review.manifestSha256 !== manifestSha256
}

function findingMetadataValid(finding: GuardPackFinding | null): boolean {
  return !!finding && nonEmptyString(finding.detector) && nonEmptyString(finding.category)
    && Number.isFinite(finding.confidence) && finding.confidence >= 0 && finding.confidence <= 1
}

function simulationCountsMatch({ total_findings: total, findings, truncated }: GuardPackSimulation) {
  const limit = 100
  return Number.isSafeInteger(total) && total >= 0 && truncated === (total > limit)
    && Array.isArray(findings) && findings.length === Math.min(total, limit)
}

export function matchesSimulation(value: unknown, packId: string, version: string): boolean {
  const reply = value as GuardPackSimulation | null
  if (reply?.status !== 'simulated' || reply.pack_id !== packId || reply.pack_version !== version) return false
  if (!hasPackDigests(reply)) return false
  const categories = reply.categories
  if (categories != null && (!Array.isArray(categories) || !categories.every(nonEmptyString))) return false
  return simulationCountsMatch(reply) && reply.findings.every(findingMetadataValid)
}

function utf8Width(codePoint: number): number {
  if (codePoint <= 0x7f) return 1
  if (codePoint <= 0x7ff) return 2
  // A lone surrogate is decoded as U+FFFD by the server, also three bytes.
  return codePoint <= 0xffff ? 3 : 4
}

/** Maps half-open UTF-8 byte ranges to textarea UTF-16 indices. */
export function findingSelections(
  sample: string,
  findings: readonly Pick<GuardPackFinding, 'start' | 'end'>[],
): ([number, number] | null)[] {
  const boundaries = new Map<number, number | null>()
  const ranges = findings.map((finding): [number, number] | null => {
    if (!finding) return null
    const { start, end } = finding
    if (!Number.isSafeInteger(start) || !Number.isSafeInteger(end) || start < 0 || end <= start) return null
    boundaries.set(start, null)
    boundaries.set(end, null)
    return [start, end]
  })
  if (boundaries.size === 0) return ranges

  let byteOffset = 0
  let unitOffset = 0
  while (unitOffset <= sample.length) {
    if (boundaries.has(byteOffset)) boundaries.set(byteOffset, unitOffset)
    const codePoint = sample.codePointAt(unitOffset)
    if (codePoint === undefined) break
    const width = utf8Width(codePoint)
    byteOffset += width
    unitOffset += width === 4 ? 2 : 1
  }

  return ranges.map((range): [number, number] | null => {
    if (range === null) return null
    const start = boundaries.get(range[0])
    const end = boundaries.get(range[1])
    return typeof start === 'number' && typeof end === 'number' ? [start, end] : null
  })
}

// ----- 2. durable identity parsing (gateway Cut semantics) ------------------

/**
 * Splits one "pack@version" identity part at the FIRST '@' (the same
 * strings.Cut the runtime materialization uses). Returns null for a
 * malformed part.
 */
export function parseIdentityPart(part: string): { packId: string; version: string } | null {
  const at = part.indexOf('@')
  if (at <= 0 || at === part.length - 1) return null
  return { packId: part.slice(0, at), version: part.slice(at + 1) }
}

/** Only a single durable pack identity can name an active row. */
export function isActivePackRow(row: GuardPackRow, activeVersion: string): boolean {
  if (activeVersion.includes(',')) return false
  const active = parseIdentityPart(activeVersion)
  return active !== null && reviewablePackRow(row) && row.pack_id === active.packId && row.pack_version === active.version
}

/** Human label for a durable version: the built-in chain is named, not blank. */
export function durableVersionLabel(activeVersion: string): string {
  return activeVersion.trim() === '' ? 'core' : activeVersion.trim()
}

// ----- 3. honest error mapping ----------------------------------------------

export interface GuardPackErrorView {
  /** Stable machine kind the page maps to copy. */
  kind: 'notFound' | 'conflict' | 'conflictState' | 'storeFailure' | 'unwired' | 'http'
  /** The server's own error text (verbatim; never rewritten by the UI). */
  serverMessage: string
  /** The LIVE durable state a 409 conflict envelope carries. */
  conflict?: { active_version?: string; previous_version?: string }
}

/**
 * Maps the transport's ApiError to the honest view. The serverMessage is the
 * API's own text: an unknown version stays "guard pack version not found",
 * a CAS loser shows the winner's live state, a store failure never reads as
 * "nothing happened" (the UI labels it a store failure with state unchanged).
 */
export function guardPackErrorView(err: unknown): GuardPackErrorView {
  const apiErr = err as { status?: number; body?: string; message?: string }
  const status = typeof apiErr?.status === 'number' ? apiErr.status : 0
  const serverMessage = typeof apiErr?.message === 'string' && apiErr.message ? apiErr.message : String(err)
  if (status === 404) return { kind: 'notFound', serverMessage }
  if (status === 409) {
    try {
      const parsed = JSON.parse(apiErr?.body ?? '') as { error?: string; current?: { active_version?: string; previous_version?: string } }
      if (parsed?.error === 'conflict' && parsed.current) {
        return { kind: 'conflictState', serverMessage, conflict: parsed.current }
      }
    } catch {
      // not the conflict envelope — a plain 409 (e.g. verification failure)
    }
    return { kind: 'conflict', serverMessage }
  }
  if (status === 500) return { kind: 'storeFailure', serverMessage }
  if (status === 503) return { kind: 'unwired', serverMessage }
  return { kind: 'http', serverMessage }
}

// ----- 4. audit journal filter ----------------------------------------------

/**
 * The guard_pack slice of one audit page. The endpoint has no resource
 * filter (api/audit.ts documents: "none are invented here"), so the page
 * filters the fetched page client-side and labels it as the first page —
 * honest scoping, not a fabricated complete history.
 */
export function filterGuardPackJournal(entries: AuditLogEntry[]): AuditLogEntry[] {
  return entries.filter(e => e.resource === 'guard_pack')
}

// ----- 5. status normalization -----------------------------------------------

export interface GuardPackStatusView {
  activeVersion: string
  previousVersion: string
  revision: number | null
  activeManifestSha256: string | null
  previousManifestSha256: string | null
  activeUnpinned: boolean
  updatedBy: string | null
  /** Null when no durable activation was ever recorded (never a zero date). */
  updatedAt: string | null
  stagedVersion: string
  activePackLoadable: boolean
  loadError: string | null
  check: string
}

type GuardPackStatusInput = Partial<{
  active_version: string
  previous_version: string
  revision: unknown
  active_manifest_sha256: unknown
  previous_manifest_sha256: unknown
  updated_by?: string
  updated_at?: string
  staged_version: string
  runtime: { active_pack_loadable?: boolean; load_error?: string; check?: string }
}>

function statusText(value: unknown): string | null {
  return typeof value === 'string' && value !== '' ? value : null
}

function statusProof(version: string, revision: number | null, hash: unknown): string | null {
  return version !== 'core' && revision !== null && revision > 0 && isManifestSha256(hash) ? hash : null
}

/** A missing runtime check never implies a healthy pack. */
export function statusView(raw: GuardPackStatusInput | null | undefined): GuardPackStatusView {
  const body: GuardPackStatusInput = raw ?? {}
  const runtime = body.runtime ?? {}
  const activeVersion = durableVersionLabel(statusText(body.active_version) ?? '')
  const previousVersion = durableVersionLabel(statusText(body.previous_version) ?? '')
  const revision = isGuardPackRevision(body.revision) ? body.revision : null
  const activeManifestSha256 = statusProof(activeVersion, revision, body.active_manifest_sha256)
  return {
    activeVersion,
    previousVersion,
    revision,
    activeManifestSha256,
    previousManifestSha256: statusProof(previousVersion, revision, body.previous_manifest_sha256),
    activeUnpinned: activeVersion !== 'core' && activeManifestSha256 === null,
    updatedBy: statusText(body.updated_by),
    updatedAt: statusText(body.updated_at),
    stagedVersion: statusText(body.staged_version) ?? '',
    activePackLoadable: runtime.active_pack_loadable === true,
    loadError: statusText(runtime.load_error),
    check: statusText(runtime.check) ?? '',
  }
}

/** Defensive list normalization (degraded/stub body → the honest empty list). */
export function packRows(raw: unknown): Array<{ dir: string; pack_id?: string; pack_version?: string; files?: number; signature_declared?: boolean; error?: string }> {
  if (!Array.isArray(raw)) return []
  return raw.filter((row): row is NonNullable<typeof row> =>
    typeof row === 'object' && row !== null && typeof (row as { dir?: unknown }).dir === 'string',
  )
}
