// The guard detector-pack surface client.
//
// Every shape mirrors the Go handlers exactly (services/admin/handlers/
// guardpacks.go + guardpacks_read.go). The chain this client serves:
// edit (operator picks a pack@version + authors on disk) → validate (dry-run
// loader) → simulate (detect-only preview) → activate/rollback (durable CAS)
// → runtime status (durable state + load check) → audit journal.
//
// Honesty contract: nothing here invents fields. The status response carries
// the DURABLE requested versions and the pack load check — never a gateway
// replica's applied version or a watch-failure count (those live in the
// gateway process; see guardpacks_read.go).

import { fetchJSON, postJSON, type RequestOptions } from './http.ts'
import { decodeComparison } from './guardPackComparisonJSON.ts'
import { activateRequestBody, revisionPrecondition, simulateRequestBody } from './guardPackRequests.ts'

/** One on-disk pack directory (GET /api/guard-packs). */
export interface GuardPackRow {
  /** Directory name under the pack root (always present). */
  dir: string
  pack_id?: string
  pack_version?: string
  files?: number
  signature_declared?: boolean
  /** Reason the directory is not loadable (empty = healthy). */
  error?: string
}

export interface GuardPackList {
  packs: GuardPackRow[]
  active_version: string
  previous_version: string
}

export interface GuardPackRuntimeStatus {
  active_pack_loadable: boolean
  load_error?: string
  /** What the check verified (server-provided, quoted verbatim by the UI). */
  check: string
}

export interface GuardPackStatus {
  active_version: string
  previous_version: string
  /** Durable state revision; zero denotes unpinned legacy or fresh state. */
  revision: number
  active_manifest_sha256?: string
  previous_manifest_sha256?: string
  updated_by?: string
  /** RFC3339; absent when no durable activation was ever recorded. */
  updated_at?: string
  staged_version: string
  runtime: GuardPackRuntimeStatus
}

export interface GuardPackScenario {
  ev_id: string
  state: 'covered' | 'partial' | 'not_covered' | 'unknown'
  reason: string
}

export interface GuardPackCoverage {
  pack_id: string
  pack_version: string
  digest: string
  key_id: string
  scenarios: GuardPackScenario[]
}

interface CoveragePin {
  version: string
  manifest_sha256: string
  digest: string
  key_id: string
}

export interface GuardPackComparisonRequest {
  pack_id: string
  current: CoveragePin
  previous: CoveragePin
}

export interface GuardPackValidation {
  status: 'valid'
  pack_id: string
  pack_version: string
  digest: string
  /** SHA-256 of the full manifest, including its signature. */
  manifest_sha256: string
  detectors: number
  signed_coverage?: GuardPackCoverage
}

export interface GuardPackFinding {
  detector: string
  category: string
  start: number
  end: number
  confidence: number
}

export interface GuardPackSimulation {
  status: 'simulated'
  pack_id: string
  pack_version: string
  digest: string
  /** SHA-256 of the full manifest, including its signature. */
  manifest_sha256: string
  total_findings: number
  truncated: boolean
  findings: GuardPackFinding[]
  /** Scan-threshold categories (Hook.Scan parity) — what runtime would act on. */
  categories?: string[]
}

export interface GuardPackMutationResult {
  status: string
  active_version: string
  previous_version: string
}

export async function listGuardPacks(opts?: RequestOptions): Promise<GuardPackList> {
  return fetchJSON<GuardPackList>('/guard-packs', opts)
}

export async function guardPackStatus(opts?: RequestOptions): Promise<GuardPackStatus> {
  return fetchJSON<GuardPackStatus>('/guard-packs/status', opts)
}

/** Dry-run the loader (SHA-256 verification + compile); stages nothing. */
export async function validateGuardPack(packId: string, version: string, opts?: RequestOptions): Promise<GuardPackValidation> {
  return postJSON<GuardPackValidation>('/guard-packs/validate', { pack_id: packId, version }, 'POST', opts)
}

export async function compareGuardPackCoverage(body: GuardPackComparisonRequest, opts?: RequestOptions): Promise<unknown> {
  return postJSON('/guard-packs/compare-coverage', body, 'POST', opts, decodeComparison)
}

export async function compareGuardPackSample(
  body: GuardPackComparisonRequest & { sample: string }, opts?: RequestOptions,
): Promise<unknown> {
  return postJSON('/guard-packs/compare-sample', body, 'POST', opts, decodeComparison)
}

/**
 * Detect-only preview: the combined built-in + pack evaluator over the
 * sample. Audit-only semantics — findings only, no action, no state change.
 */
export async function simulateGuardPack(packId: string, version: string, sample: string, opts?: RequestOptions): Promise<GuardPackSimulation> {
  return postJSON<GuardPackSimulation>('/guard-packs/simulate', simulateRequestBody(packId, version, sample), 'POST', opts)
}

export async function activateGuardPack(
  packId: string, version: string, opts?: RequestOptions, expectedManifestSha256?: string, expectedRevision?: number,
): Promise<GuardPackMutationResult> {
  const body = activateRequestBody(packId, version, expectedManifestSha256, expectedRevision)
  return postJSON<GuardPackMutationResult>('/guard-packs/activate', body, 'POST', opts)
}

export async function rollbackGuardPack(opts?: RequestOptions, expectedRevision?: number): Promise<GuardPackMutationResult> {
  return postJSON<GuardPackMutationResult>('/guard-packs/rollback', revisionPrecondition(expectedRevision), 'POST', opts)
}
