import { useCallback, useEffect, useLayoutEffect, useState } from 'react'
import { listRequests } from '../../api/requests'

export type SetupRequestEntryState = 'idle' | 'checking' | 'invalid' | 'unavailable'

// Verify the URL request ID against the current organization on every scope change.
// A failed history read must allow a retry without changing the URL.
export function useSetupRequestEvidence(org: string, requestIdParam: string): {
  evidenceRequest: string | null
  verifiedRevision: number
  requestEntry: string
  setRequestEntry: (value: string) => void
  entryState: SetupRequestEntryState
  retryCheck: () => void
} {
  const id = requestIdParam.trim()
  const [evidenceRequest, setEvidenceRequest] = useState<string | null>(null)
  const [requestEntry, setRequestEntry] = useState(id)
  const [entryState, setEntryState] = useState<SetupRequestEntryState>('idle')
  const [verifiedRevision, setVerifiedRevision] = useState(0)
  const [checkNonce, setCheckNonce] = useState(0)
  const retryCheck = useCallback(() => {
    setEvidenceRequest(null)
    setCheckNonce(n => n + 1)
  }, [])

  // Clear the old scope before paint. Retries and late replies must not overwrite edits.
  useLayoutEffect(() => {
    setRequestEntry(id)
    setEvidenceRequest(null)
    setEntryState('idle')
  }, [org, id])

  useEffect(() => {
    if (!org || !id) return
    let cancelled = false
    setEntryState('checking')
    void (async () => {
      const { data } = await listRequests({ orgId: org, page: 1, pageSize: 1, requestId: id })
      if (cancelled) return
      // Only an empty result proves no match. A different row contradicts the scoped query.
      if (!Array.isArray(data)) return setEntryState('unavailable')
      if (data.length === 0) return setEntryState('invalid')
      if (data.length !== 1 || data[0]?.org_id !== org || data[0].request_id !== id) {
        return setEntryState('unavailable')
      }
      setEvidenceRequest(id)
      setVerifiedRevision(n => n + 1)
      setEntryState('idle')
    })().catch(() => { if (!cancelled) setEntryState('unavailable') })
    return () => { cancelled = true }
  }, [org, id, checkNonce])

  return { evidenceRequest, verifiedRevision, requestEntry, setRequestEntry, entryState, retryCheck }
}
