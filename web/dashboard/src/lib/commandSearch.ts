export interface CommandOption {
  id: string
  label: string
  section: string
  keywords?: string[]
  /** Navigation actions use a scoped hash instead of a page ID. */
  href?: string
}

export function filterCommands(query: string, commands: CommandOption[]): CommandOption[] {
  const q = query.trim().toLowerCase()
  if (q === '') return commands
  return commands.filter(
    c =>
      c.label.toLowerCase().includes(q) ||
      c.section.toLowerCase().includes(q) ||
      (c.keywords ?? []).some(k => k.toLowerCase().includes(q)),
  )
}
