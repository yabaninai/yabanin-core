import { ApiError } from '../api/transport.ts'

export type DetailFailure = 'not-found' | 'failed'

export function detailFailure(error: unknown): DetailFailure {
  return error instanceof ApiError && error.status === 404 ? 'not-found' : 'failed'
}

export function selectedDrawerDetail<T>(selection: string, result: {
  selection: string
  detail: T | null
  failure?: DetailFailure | null
} | null) {
  if (!result || result.selection !== selection) return { detail: null, loading: true, failure: null }
  return { detail: result.detail, loading: false, failure: result.failure ?? null }
}
