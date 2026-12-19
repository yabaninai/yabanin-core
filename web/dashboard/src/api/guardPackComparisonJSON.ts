// 20,000 matches with two 128-byte identifiers per row fit in 8 MiB.
const MAX_REPLY_BYTES = 8 * 1024 * 1024

function memberCount(text: string): number {
  let fields = 0
  let quoted = false
  for (let i = 0; i < text.length; i++) {
    if (quoted && text[i] === '\\') i++
    else if (text[i] === '"') quoted = !quoted
    else if (!quoted && text[i] === ':') fields++
  }
  return fields
}

function parseComparison(text: string): unknown {
  let fields = 0
  let parsed: unknown
  try {
    parsed = JSON.parse(text, (_key, value: unknown) => {
      if (value !== null && typeof value === 'object' && !Array.isArray(value)) fields += Object.keys(value).length
      return value
    })
  } catch {
    throw new SyntaxError('Invalid pack comparison')
  }
  // JSON.parse keeps only the last value for a duplicate member.
  if (fields !== memberCount(text)) throw new SyntaxError('Duplicate comparison field')
  return parsed
}

export async function decodeComparison(response: Response): Promise<unknown> {
  if (response.status !== 200 || !response.body) {
    void response.body?.cancel().catch(() => {})
    throw new Error('Missing pack comparison')
  }
  const reader = response.body.getReader()
  const decoder = new TextDecoder('utf-8', { fatal: true })
  let text = ''
  let size = 0
  try {
    while (true) {
      const { done, value } = await reader.read()
      if (done) return parseComparison(text + decoder.decode())
      size += value.byteLength
      if (size > MAX_REPLY_BYTES) throw new RangeError('Pack comparison too large')
      text += decoder.decode(value, { stream: true })
    }
  } catch (error) {
    void reader.cancel().catch(() => {})
    throw error
  } finally {
    reader.releaseLock()
  }
}
