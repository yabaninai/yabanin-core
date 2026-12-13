export function capturedModel(raw: unknown): string | undefined {
  let value = raw
  if (typeof raw === 'string') {
    try { value = JSON.parse(raw) } catch { return undefined }
  }
  if (!value || typeof value !== 'object' || !('model' in value)) return undefined
  const model = (value as { model?: unknown }).model
  return typeof model === 'string' && model.trim() ? model : undefined
}

export function modelChanged(requested: unknown, upstreamRequest: unknown): boolean {
  const sent = capturedModel(upstreamRequest)
  return typeof requested === 'string' && !!requested.trim() && !!sent && requested !== sent
}
