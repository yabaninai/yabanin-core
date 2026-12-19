/** The exact POST /api/guard-packs/simulate body. */
export function simulateRequestBody(packId: string, version: string, sample: string): { pack_id: string; version: string; sample: string } {
  return { pack_id: packId, version, sample }
}

export function isGuardPackRevision(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0
}

export function revisionPrecondition(expectedRevision?: number): { expected_revision?: number } {
  if (expectedRevision === undefined) return {}
  if (!isGuardPackRevision(expectedRevision)) throw new RangeError('Invalid guard pack revision')
  return { expected_revision: expectedRevision }
}

export function activateRequestBody(
  packId: string, version: string, expectedManifestSha256?: string, expectedRevision?: number,
): { pack_id: string; version: string; expected_manifest_sha256?: string; expected_revision?: number } {
  const body = { pack_id: packId, version, ...revisionPrecondition(expectedRevision) }
  return expectedManifestSha256 === undefined ? body : { ...body, expected_manifest_sha256: expectedManifestSha256 }
}
