// The MCP credentials client module.
//
// Frozen contracts, read from the handlers (services/admin/handlers/
// mcp_credentials_handlers.go, mcp_servers_handlers.go, router_mcp.go) and
// the gateway flow (pkg/gateway/mcpcredflow.go):
//
//   GET    /api/organizations/{org}/mcp/servers                        → McpServer[]
//   PUT    /api/organizations/{org}/mcp/servers/{name}/credential      body {kind, secret} → masked row
//   GET    /api/organizations/{org}/mcp/servers/{name}/credential      → masked row (404 = no credential)
//   DELETE /api/organizations/{org}/mcp/servers/{name}/credential
//   GET    /api/organizations/{org}/mcp/servers/{name}/grants          → Grant[]
//   DELETE /api/organizations/{org}/mcp/servers/{name}/grants/{agent}  (revoking a grant orphans the
//                                                                      agent's user credentials server-side)
//
// Per-user list and revoke use the same admin session as server credentials.
//
// Secrets are WRITE-ONLY everywhere: a submitted value rides the request
// body exactly once and is never retained by this module (no module state,
// no storage). Server-level reads carry only a mask, never the full secret.
//
// The gateway flow endpoints (POST /api/mcp/credentials/{server},
// POST /api/mcp/auth/{server}/begin) are agent-principal (yag_) surfaces.
// They are not part of operator credential administration.

import { fetchJSON, postJSON } from './http.ts'
import type { RequestOptions } from './transport.ts'
import { listMcpServers, type McpServer } from './mcp.ts'

export type { McpServer }
export { listMcpServers }

/** Per-user credential statuses (mcp_user_credentials_status_check vocabulary, adminstore). */
export type McpUserCredStatus = 'pending' | 'active' | 'orphaned' | 'needs_reauth' | 'needs_update'

const mcpCredKinds = ['headers', 'oauth'] as const

/** Credential kinds the store validates. */
export type McpCredKind = (typeof mcpCredKinds)[number]

/** Masked server-level credential row (adminstore.MCPServerCredential). */
export interface McpServerCredential {
  server_name: string
  kind: string
  secret_last4: string
  has_secret: boolean
  enabled: boolean
  version: number
  created_at: string
  updated_at: string
}

/** Masked per-user credential row (adminstore.MCPUserCredential). */
export interface McpUserCredential {
  id: string
  org_id: string
  server_id: string
  server_name: string
  agent_key_id: string
  kind: McpCredKind
  secret_last4: string
  status: McpUserCredStatus
  version: number
  expires_at?: string
  created_at: string
  updated_at: string
  has_secret: boolean
}

/** Per-agent grant (mcpagg.Grant). */
export interface McpGrant {
  id: string
  org_id: string
  agent_id: string
  server_name: string
  allowed_tools: string[]
  enabled: boolean
  created_at: string
  updated_at: string
}

/** PUT …/credential body — the secret material rides the body exactly once. */
export interface McpCredentialPut {
  kind: McpCredKind
  /** Headers object ({Authorization: "Bearer …"}) or oauth client config. */
  secret: Record<string, unknown>
}

/** POST /api/mcp/auth/{server}/begin response (gateway mcpcredflow.go). */
export interface McpOAuthBegin {
  url: string
  state: string
  redirect: string
}

export async function getMcpServerCredential(orgId: string, name: string, opts?: RequestOptions): Promise<McpServerCredential | null> {
  try {
    return await fetchJSON<McpServerCredential>(
      `/organizations/${encodeURIComponent(orgId)}/mcp/servers/${encodeURIComponent(name)}/credential`, opts)
  } catch (err) {
    if (err instanceof Error && 'status' in err && (err as { status?: number }).status === 404) return null
    throw err
  }
}

export async function putMcpServerCredential(orgId: string, name: string, put: McpCredentialPut, opts?: RequestOptions): Promise<McpServerCredential> {
  return postJSON<McpServerCredential>(
    `/organizations/${encodeURIComponent(orgId)}/mcp/servers/${encodeURIComponent(name)}/credential`, put, 'PUT', opts)
}

export async function deleteMcpServerCredential(orgId: string, name: string, opts?: RequestOptions): Promise<void> {
  await postJSON(`/organizations/${encodeURIComponent(orgId)}/mcp/servers/${encodeURIComponent(name)}/credential`, {}, 'DELETE', opts)
}

export async function listMcpGrants(orgId: string, name: string, opts?: RequestOptions): Promise<McpGrant[]> {
  const rows = await fetchJSON<McpGrant[] | null>(
    `/organizations/${encodeURIComponent(orgId)}/mcp/servers/${encodeURIComponent(name)}/grants`, opts)
  return Array.isArray(rows) ? rows : []
}

export async function deleteMcpGrant(orgId: string, name: string, agentId: string, opts?: RequestOptions): Promise<void> {
  await postJSON(
    `/organizations/${encodeURIComponent(orgId)}/mcp/servers/${encodeURIComponent(name)}/grants/${encodeURIComponent(agentId)}`,
    {}, 'DELETE', opts)
}

const userCredentialTextFields = [
  'id', 'org_id', 'server_id', 'server_name', 'agent_key_id', 'secret_last4', 'created_at', 'updated_at',
] as const
const userCredentialKinds = new Set<unknown>(mcpCredKinds)
const userCredentialStatuses = new Set<unknown>(['pending', 'active', 'orphaned', 'needs_reauth', 'needs_update'])
const userCredentialFields = new Set<string>([...userCredentialTextFields, 'kind', 'status', 'has_secret', 'version', 'expires_at'])

function isMcpUserCredential(value: unknown): value is McpUserCredential {
  if (value === null || typeof value !== 'object') return false
  const row = value as Record<string, unknown>
  if (!userCredentialTextFields.every(field => typeof row[field] === 'string')) return false
  return Object.keys(row).every(field => userCredentialFields.has(field)) &&
    userCredentialKinds.has(row.kind) && userCredentialStatuses.has(row.status) &&
    typeof row.has_secret === 'boolean' && Number.isSafeInteger(row.version) &&
    (row.expires_at === undefined || typeof row.expires_at === 'string')
}

export async function listMcpUserCredentials(orgId: string, opts?: RequestOptions): Promise<McpUserCredential[]> {
  const rows = await fetchJSON<unknown>(`/organizations/${encodeURIComponent(orgId)}/mcp/user-credentials`, opts)
  if (!Array.isArray(rows) || !rows.every(isMcpUserCredential) || rows.some(row => row.org_id.toLowerCase() !== orgId.toLowerCase())) {
    throw new Error('Invalid MCP user credential list')
  }
  return rows
}

export async function deleteMcpUserCredential(orgId: string, server: string, agentId: string, confirmation: string, opts?: RequestOptions): Promise<void> {
  await postJSON(
    `/organizations/${encodeURIComponent(orgId)}/mcp/user-credentials/${encodeURIComponent(server)}/${encodeURIComponent(agentId)}`,
    { confirmation }, 'DELETE', opts)
}

/**
 * Submits (or rotates) the agent's headers credential — gateway flow,
 * agent-principal surface. The values object is serialized into the body
 * exactly once; nothing is retained here.
 */
export async function submitMcpUserHeaders(orgId: string, server: string, headers: Record<string, string>, opts?: RequestOptions): Promise<McpUserCredential> {
  return postJSON<McpUserCredential>(
    `/mcp/credentials/${encodeURIComponent(server)}`, { headers }, 'POST',
    { ...opts, headers: { ...(opts?.headers ?? {}), 'X-Org-Id': orgId } })
}

/** Starts the agent's oauth flow — gateway flow, agent-principal surface. */
export async function beginMcpUserOAuth(orgId: string, server: string, opts?: RequestOptions): Promise<McpOAuthBegin> {
  return postJSON<McpOAuthBegin>(
    `/mcp/auth/${encodeURIComponent(server)}/begin`, {}, 'POST',
    { ...opts, headers: { ...(opts?.headers ?? {}), 'X-Org-Id': orgId } })
}
