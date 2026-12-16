import type { CommandOption } from './commandSearch.ts'
import type { NavSectionView } from '../components/shell/Sidebar'

export { filterCommands, type CommandOption } from './commandSearch.ts'

export function buildCommands(
  sections: NavSectionView[],
  canAccess: (access: { anyOrg: string[] }) => boolean,
  t: (key: string) => string,
): CommandOption[] {
  const commands: CommandOption[] = sections.flatMap(section =>
    section.items.filter(item => !item.locked && !item.href).map(item => ({
      id: item.id, label: t(item.labelKey), section: t(section.labelKey), keywords: [item.id],
    })),
  )
  const section = t('palette.sectionActions')
  if (canAccess({ anyOrg: ['requests.read'] })) commands.push({
    id: 'palette-requests-errors', label: t('palette.actionRequestsErrors'), section,
    href: actionHref('requests-explorer', { query: ERRORS_ONLY_YQL }),
  })
  if (canAccess({ anyOrg: ['keys.manage'] })) commands.push({
    id: 'palette-key-create', label: t('palette.actionNewKey'), section, href: actionHref('keys'),
  })
  return commands
}

/** Group a flat command list by section, preserving first-seen order. */
export function groupCommands(commands: CommandOption[]): Array<{ section: string; items: CommandOption[] }> {
  const order: string[] = []
  const bySection = new Map<string, CommandOption[]>()
  for (const command of commands) {
    let items = bySection.get(command.section)
    if (!items) {
      items = []
      bySection.set(command.section, items)
      order.push(command.section)
    }
    items.push(command)
  }
  return order.map(section => ({ section, items: bySection.get(section)! }))
}

/** The committed YQL of the errors-only explorer view (queryLang registry). */
export const ERRORS_ONLY_YQL = 'status >= 400'

/**
 * Hash for a palette navigation action: the current hash query (org scope,
 * locale — the GlobalScope continuity contract) with the extra params set,
 * the stale inspect param dropped. A blank extra never encodes as `key=`.
 */
export function actionHref(target: string, extra: Record<string, string> = {}): string {
  const params = new URLSearchParams(
    typeof window === 'undefined'
      ? ''
      : (window.location.hash.split('?')[1] ?? ''),
  )
  params.delete('inspect')
  for (const [key, value] of Object.entries(extra)) {
    if (value.trim() !== '') params.set(key, value.trim())
  }
  const qs = params.toString()
  return `#${target}${qs ? `?${qs}` : ''}`
}
