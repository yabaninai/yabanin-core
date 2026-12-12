import { useCallback, useEffect, useRef, useState } from 'react'
import { ApiError } from '../api/transport'
import { idleRead, readView, reduceRead, type ReadFailure, type ScopedRead } from '../lib/scopedRead'

// The read lifecycle shared by the routing-map screen: one load per scope
// key. A key change aborts the in-flight read and starts clean, so nothing
// of the previous scope stays on screen while the new one loads or fails,
// and a late completion of a superseded read cannot write state.

export interface ScopedReadApi<T> {
  /** State of the current key only. */
  view: ScopedRead<T>
  /** Reloads the current key — the one next action after a failure. */
  retry: () => void
}

export function useScopedRead<T>(scope: readonly string[], read: (signal: AbortSignal) => Promise<T>): ScopedReadApi<T> {
  const key = scope.join('\u0000')
  const enabled = scope.length > 0 && scope.every(part => part !== '')
  const [state, setState] = useState<ScopedRead<T>>(() => idleRead(key))
  const [attempt, setAttempt] = useState(0)
  const newest = useRef(0)
  // The read closes over its scope; only the key may re-run the effect.
  const latest = useRef(read)
  useEffect(() => { latest.current = read })

  useEffect(() => {
    const load = ++newest.current
    if (!enabled) {
      setState(prev => reduceRead(prev, { type: 'reset', key, load }))
      return
    }
    const controller = new AbortController()
    setState(prev => reduceRead(prev, { type: 'start', key, load }))
    latest.current(controller.signal).then(
      data => setState(prev => reduceRead(prev, { type: 'succeed', key, load, data })),
      (error: unknown) => setState(prev => reduceRead(prev, { type: 'fail', key, load, failure: failureOf(error) })),
    )
    return () => controller.abort()
  }, [key, enabled, attempt])

  const retry = useCallback(() => setAttempt(n => n + 1), [])
  return { view: readView(state, key), retry }
}

function failureOf(error: unknown): ReadFailure {
  if (error instanceof ApiError) return { status: error.status, message: error.message }
  return { message: String(error) }
}
