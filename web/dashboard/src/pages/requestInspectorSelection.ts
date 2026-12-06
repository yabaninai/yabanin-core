export function selectedDrawerDetail<T>(selection: string, result: { selection: string; detail: T | null } | null) {
  if (!result || result.selection !== selection) return { detail: null, loading: true }
  return { detail: result.detail, loading: false }
}
