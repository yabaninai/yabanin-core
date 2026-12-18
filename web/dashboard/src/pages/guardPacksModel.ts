// The audit endpoint has no resource filter. Restrict the local filter to the returned page.

import type { AuditLogEntry } from '../api/audit.ts'
import type { GuardPackRow } from '../api/guardPacks.ts'

export type { RequestOptions } from '../api/http.ts'

// ----- 1. wire payloads -----------------------------------------------------

/** The exact POST /api/guard-packs/simulate body. */
export function simulateRequestBody(packId: string, version: string, sample: string): { pack_id: string; version: string; sample: string } {
  return { pack_id: packId, version, sample }
}

/** The exact POST /api/guard-packs/activate body. */
export function activateRequestBody(
  packId: string, version: string, expectedManifestSha256?: string,
): { pack_id: string; version: string; expected_manifest_sha256?: string } {
  const body = { pack_id: packId, version }
  return expectedManifestSha256 === undefined ? body : { ...body, expected_manifest_sha256: expectedManifestSha256 }
}

export interface GuardPackReview {
  dir: string
  packId: string
  version: string
  manifestSha256: string
}

type ReviewResponse = Partial<Record<'status' | 'pack_id' | 'pack_version' | 'manifest_sha256', unknown>>

function nonEmptyString(value: unknown): value is string {
  return typeof value === 'string' && value.trim().length > 0
}

export function reviewablePackRow(row: GuardPackRow): row is GuardPackRow & { pack_id: string; pack_version: string } {
  return !row.error && row.dir === row.pack_id && nonEmptyString(row.pack_id) && nonEmptyString(row.pack_version)
}

export function isManifestSha256(value: unknown): value is string {
  return typeof value === 'string' && value.length === 64 && /^[0-9a-f]{64}$/.test(value)
}

export function createGuardPackReview(row: GuardPackRow, result: ReviewResponse | null | undefined): GuardPackReview | null {
  if (!reviewablePackRow(row) || result?.status !== 'valid') return null
  if (result.pack_id !== row.pack_id || result.pack_version !== row.pack_version) return null
  if (!isManifestSha256(result.manifest_sha256)) return null
  return { dir: row.dir, packId: row.pack_id, version: row.pack_version, manifestSha256: result.manifest_sha256 }
}

export function reviewForRow(row: GuardPackRow, review: GuardPackReview | undefined): GuardPackReview | null {
  if (!review || !reviewablePackRow(row)) return null
  if (review.dir !== row.dir || review.packId !== row.pack_id || review.version !== row.pack_version) return null
  return isManifestSha256(review.manifestSha256) ? review : null
}

export function simulationInvalidatesReview(
  review: Pick<GuardPackReview, 'packId' | 'version'> & { manifestSha256?: string },
  packId: string,
  version: string,
  manifestSha256: unknown,
): boolean {
  if (review.packId !== packId || review.version !== version) return false
  return review.manifestSha256 === undefined || review.manifestSha256 !== manifestSha256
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

/**
 * The pack directory the durable active version names — null for the
 * built-in chain ('' or 'core') and for a joined multi-pack identity, where
 * no single row is "the active one".
 */
export function activePackDir(activeVersion: string): string | null {
  const trimmed = activeVersion.trim()
  if (trimmed === '' || trimmed === 'core') return null
  if (trimmed.includes(',')) return null
  return parseIdentityPart(trimmed)?.packId ?? null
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
  revision: number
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

function statusRevision(value: unknown): number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value > 0 ? value : 0
}

function statusProof(version: string, revision: number, hash: unknown): string | null {
  return version !== 'core' && revision > 0 && isManifestSha256(hash) ? hash : null
}

/** A missing runtime check never implies a healthy pack. */
export function statusView(raw: GuardPackStatusInput | null | undefined): GuardPackStatusView {
  const body: GuardPackStatusInput = raw ?? {}
  const runtime = body.runtime ?? {}
  const activeVersion = durableVersionLabel(statusText(body.active_version) ?? '')
  const previousVersion = durableVersionLabel(statusText(body.previous_version) ?? '')
  const revision = statusRevision(body.revision)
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
