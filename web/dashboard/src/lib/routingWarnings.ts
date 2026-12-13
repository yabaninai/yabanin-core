// The routing map's warning copy: the ONE mapping from the server's warning
// codes to labels and detail, shared by RoutingMapPage (panel rows, table
// chips) and RoutingGraph (node marks, accessible names, inspector). A code
// the UI has no copy for stays raw data — shown verbatim, never hidden and
// never given a borrowed label.
import type { RoutingMapWarning, RoutingMapWarningCode } from '../api/routing.ts'

/** Warning code → i18n key; exhaustive over the codes the UI knows. */
const WARNING_LABEL_KEY: Record<RoutingMapWarningCode, string> = {
  chain_cycle: 'routingMap.warnCycle',
  chain_target_missing: 'routingMap.warnTargetMissing',
  alias_target_missing: 'routingMap.warnTargetMissing',
  rule_target_missing: 'routingMap.warnTargetMissing',
  chain_target_disabled: 'routingMap.warnTargetDisabled',
  alias_target_disabled: 'routingMap.warnTargetDisabled',
  rule_target_disabled: 'routingMap.warnTargetDisabled',
  rule_overlap: 'routingMap.warnOverlap',
}

// Structural subset of the i18next TFunction: t(key) and t(key, values).
export type Translator = (key: string, values?: Record<string, number>) => string

/** The i18n key labeling code, or the code itself when the UI has no label for it. */
export function warningLabelKey(code: string): string {
  // Own property only: an inherited name such as "toString" is not a label.
  return Object.prototype.hasOwnProperty.call(WARNING_LABEL_KEY, code)
    ? WARNING_LABEL_KEY[code as RoutingMapWarningCode]
    : code
}

/** Localized label for a warning code; an unlabeled code is returned verbatim. */
export function warningLabel(code: string, t: Translator): string {
  const key = warningLabelKey(code)
  return key === code ? code : t(key)
}

/**
 * The explanatory detail of a warning. rule_overlap is the one code the UI
 * renders from structured facts — its bounded peer count — so that detail is
 * localized; every other code, and an overlap that arrived without its
 * count, shows the server's English diagnostic verbatim.
 */
export function warningDetail(w: RoutingMapWarning, t: Translator): string {
  if (w.code === 'rule_overlap' && typeof w.peer_count === 'number' && w.peer_count >= 1) {
    return t('routingMap.warnOverlapDetail', { peers: w.peer_count })
  }
  return w.message
}

/**
 * The `source → target` identity of a warning row: the server's target when
 * it names a routing target, the source alone otherwise. An overlap names no
 * target — its peers are rules, each flagged by its own row.
 */
export function warningIdentity(w: RoutingMapWarning): string {
  return w.target ? `${w.source} → ${w.target}` : w.source
}
