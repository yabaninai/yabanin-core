// One scoped read (an org, or an org and a window → its data). The state
// carries the key it belongs to and the id of its newest load, so data read
// under one scope is never shown under another: a view for a different key
// exposes nothing, and a completion that is not the newest load of the
// current key writes nothing — including the render that happens before the
// reload effect has run.

export interface ReadFailure {
  /** HTTP status of the failed read; absent for network, timeout and response-shape failures. */
  status?: number
  message: string
}

export interface ScopedRead<T> {
  /** Scope key; '' when nothing is scoped. */
  key: string
  /** Identity of the newest load; completions of any other load are ignored. */
  load: number
  phase: 'idle' | 'loading' | 'ready' | 'failed'
  /** Read under `key`: kept across a reload of the same key, never across keys. */
  data: T | null
  failure: ReadFailure | null
}

export type ReadAction<T> =
  | { type: 'start'; key: string; load: number }
  | { type: 'reset'; key: string; load: number }
  | { type: 'succeed'; key: string; load: number; data: T }
  | { type: 'fail'; key: string; load: number; failure: ReadFailure }

export function idleRead<T>(key: string): ScopedRead<T> {
  return { key, load: 0, phase: 'idle', data: null, failure: null }
}

/**
 * A same-key reload keeps the previous data on screen as stale; any other
 * key starts empty. `succeed`/`fail` apply only to the newest load of their
 * own key — a superseded load can neither land its data nor raise an error.
 * A failure drops the data: old rows are never painted as current.
 */
export function reduceRead<T>(state: ScopedRead<T>, action: ReadAction<T>): ScopedRead<T> {
  if (action.type === 'start') {
    const data = state.key === action.key ? state.data : null
    return { key: action.key, load: action.load, phase: 'loading', data, failure: null }
  }
  if (action.type === 'reset') return { key: action.key, load: action.load, phase: 'idle', data: null, failure: null }
  if (state.key !== action.key || state.load !== action.load) return state
  if (action.type === 'succeed') {
    return { key: action.key, load: action.load, phase: 'ready', data: action.data, failure: null }
  }
  return { key: action.key, load: action.load, phase: 'failed', data: null, failure: action.failure }
}

/** The state that may be rendered for `key`; another key's state is never exposed. */
export function readView<T>(state: ScopedRead<T>, key: string): ScopedRead<T> {
  return state.key === key ? state : idleRead(key)
}
