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
