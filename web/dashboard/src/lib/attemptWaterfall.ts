import type { RequestAttempt, RequestAttemptPage } from '../api/requests.ts'

export function attemptRowKey(keys: readonly string[]): string | undefined {
  return keys.length === 1 && /^\+?0*[1-9]\d*$/.test(keys[0]) ? keys[0] : undefined
}

export function attemptCoverageState(page: RequestAttemptPage) {
  if (page.coverage !== 'complete') return page.coverage
  return page.attempts?.length ? 'recorded' : 'zero'
}

export function attemptWaterfall(attempts: readonly RequestAttempt[]) {
  const rows = attempts.map(attemptTiming)
  const endMs = rows.reduce((end, row) => row.span ? Math.max(end, row.span.end) : end, 0)
  return { rows, endMs }
}

export type AttemptTiming = ReturnType<typeof attemptTiming>

function attemptTiming(attempt: RequestAttempt) {
  const startMs = usableClock(attempt.start_ms)
  const firstByteMs = usableClock(attempt.first_byte_ms)
  const endMs = usableClock(attempt.end_ms)
  if (later(startMs, endMs) || later(startMs, firstByteMs) || later(firstByteMs, endMs)) {
    return { attempt, startMs: null, firstByteMs: null, endMs: null, durationMs: null, span: null }
  }
  const span = startMs !== null && endMs !== null ? { start: startMs, end: endMs } : null
  return { attempt, startMs, firstByteMs, endMs, durationMs: span ? span.end - span.start : null, span }
}

// Zero wire offsets are unmeasured, but equal positive offsets yield a measured zero duration.
function usableClock(value: number | null) {
  return value !== null && Number.isSafeInteger(value) && value > 0 ? value : null
}

function later(a: number | null, b: number | null) {
  return a !== null && b !== null && a > b
}

export function appendAttemptPage(current: RequestAttemptPage, next: RequestAttemptPage): RequestAttemptPage {
  if (!current.next_cursor || current.next_cursor === next.next_cursor
    || current.invocation_id !== next.invocation_id || current.coverage !== next.coverage) {
    throw new Error('invalid attempt continuation')
  }
  const { attempts: previous = [] } = current
  const { attempts: more = [] } = next
  const last = previous[previous.length - 1]
  const first = more[0]
  if (!last || !first || first.ordinal <= last.ordinal) throw new Error('invalid attempt continuation')
  return { ...next, attempts: [...previous, ...more] }
}
