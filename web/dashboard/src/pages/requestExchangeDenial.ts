import { ApiError } from '../api/transport.ts'

// The admin API's two fail-closed refusals of the disclosure flow
// (request_payload_grants.go, request_list.go), matched by status AND verbatim
// message so a replayed, expired or non-root 403 is never mislabeled as one.
export type ExchangeDenial = 'ambiguous' | 'retention'

// A failed disclosure carries no message of its own: a parse or network
// error can quote response text, and that text may be the payload itself.
export type ExchangeFailure =
  | { kind: 'denied'; denial: ExchangeDenial }
  | { kind: 'failed' }

const DENIALS: ReadonlyArray<readonly [number, string, ExchangeDenial]> = [
  [409, 'request payload grant target is ambiguous; bind one physical row', 'ambiguous'],
  [403, 'original payload retention is disabled', 'retention'],
]

export function exchangeFailure(error: unknown): ExchangeFailure {
  if (!(error instanceof ApiError)) return { kind: 'failed' }
  const match = DENIALS.find(([status, code]) => error.status === status && error.code === code)
  return match ? { kind: 'denied', denial: match[2] } : { kind: 'failed' }
}
