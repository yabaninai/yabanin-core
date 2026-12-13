import { fetchJSON, postJSON, type RequestOptions } from './http.ts'

export interface VerifiedRoute {
  model_name: string
  provider: string
  upstream_url: string
  enabled: boolean
  key_version: number
  chat_verified_at?: string
  key_last4?: string
}

type Registration = Pick<VerifiedRoute, 'model_name' | 'provider' | 'upstream_url'> & {
  upstream_api_key: string
  revision: number
}

function route(org: string) {
  return `/orgs/${encodeURIComponent(org)}/verified-chat-models`
}

function scoped(org: string, opts?: RequestOptions) {
  return { ...opts, headers: { ...opts?.headers, 'X-Yabanin-Org-Id': org } }
}

export function listVerifiedChat(org: string, opts?: RequestOptions) {
  return fetchJSON<{ available: boolean; data?: VerifiedRoute[] }>(route(org), scoped(org, opts))
}

export async function activateVerifiedChat(org: string, body: Registration, opts?: RequestOptions) {
  await postJSON(route(org), body, 'POST', scoped(org, opts))
}

export async function disableVerifiedChat(org: string, row: VerifiedRoute, opts?: RequestOptions) {
  const path = `${route(org)}/${encodeURIComponent(row.model_name)}?revision=${row.key_version}`
  await postJSON(path, {}, 'DELETE', scoped(org, opts))
}
