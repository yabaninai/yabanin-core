
import { fetchJSON, postJSON, listQuery, DEFAULT_PAGE_SIZE, type Paginated, type ListSortParams, type RequestOptions } from './http.ts'

export interface RoutingRule {
  id: string
  org_id: string
  match_expr: string
  target_model: string
  priority: number
  enabled: boolean
}

export async function listRoutingRules(orgId: string, page = 1, opts?: RequestOptions & ListSortParams & { pageSize?: number }): Promise<Paginated<RoutingRule>> {
  return fetchJSON(`/rules?org_id=${encodeURIComponent(orgId)}&${listQuery(page, opts?.pageSize ?? DEFAULT_PAGE_SIZE, opts?.sort, opts?.dir)}`, opts)
}

export async function createRoutingRule(orgId: string, matchExpr: string, targetModel: string, priority: number, opts?: RequestOptions): Promise<RoutingRule> {
  return postJSON('/rules', { org_id: orgId, match_expr: matchExpr, target_model: targetModel, priority }, 'POST', opts)
}

/** PUT /api/rules/{id} — partial update (empty fields are ignored server-side). */
export async function updateRoutingRule(
  id: string,
  values: { match_expr?: string; target_model?: string; priority?: number },
  opts?: RequestOptions,
): Promise<void> {
  await postJSON(`/rules/${encodeURIComponent(id)}`, values, 'PUT', opts)
}

/** PUT /api/rules/{id}/enable — toggle a rule without touching its fields.
 *
 * expectedEnabled asserts the state the caller saw: when that view is stale
 * the server rejects with 409, carrying the rule's current state in the
 * error body, instead of silently canceling a newer decision. Omitting it
 * sends the unconditional request, as every earlier caller did. */
export async function setRoutingRuleEnabled(
  id: string,
  enabled: boolean,
  opts?: RequestOptions & { expectedEnabled?: boolean },
): Promise<void> {
  const body: Record<string, unknown> = { enabled }
  if (opts?.expectedEnabled !== undefined) body.expected_enabled = opts.expectedEnabled
  await postJSON(`/rules/${encodeURIComponent(id)}/enable`, body, 'PUT', opts)
}

/** DELETE /api/rules/{id}. */
export async function deleteRoutingRule(id: string, opts?: RequestOptions): Promise<void> {
  await postJSON(`/rules/${encodeURIComponent(id)}`, {}, 'DELETE', opts)
}

// ===== Server-side rules preview (POST /api/rules/preview) =====
//
// The server is the single arbiter: the candidate is compiled and evaluated
// by the same evaluator.Snapshot the gateway uses. The root-only handler
// resolves scope from the authorized context or the requested scope header.

export interface RulePreviewSample {
  model_requested?: string
  session_id?: string
  client_ip?: string
  user_agent?: string
}

export interface RulePreviewTerm {
  field: string
  operator: string
  value: string
  actual: string
  matched: boolean
}

export interface RulePreviewResult {
  index: number
  requested_model: string
  matched: boolean
  /** Where the request would route: the candidate target on match, else the requested model. */
  effective_model: string
  terms: RulePreviewTerm[]
}

export interface RulePreviewResponse {
  org_id: string
  match_expr: string
  target_model: string
  priority: number
  results: RulePreviewResult[]
  summary: { total: number; matched: number }
}

export interface RulePreviewRequest {
  match_expr: string
  target_model: string
  priority: number
  samples: RulePreviewSample[]
}

/** Evaluate a draft rule against sample requests. Errors are typed
 *  ApiErrors — the server answers 400 {reason: "invalid_match_expression"}
 *  for an expression that would never match, so the UI can say so honestly. */
export async function previewRoutingRule(orgId: string, body: RulePreviewRequest, opts?: RequestOptions): Promise<RulePreviewResponse> {
  return postJSON('/rules/preview', body, 'POST', { ...opts, headers: { ...opts?.headers, 'X-Yabanin-Org-Id': orgId } })
}
