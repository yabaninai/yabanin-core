import type { RequestDetail } from '../api/requests'

type Translate = (key: string, options?: Record<string, unknown>) => string

type AnswerView = NonNullable<RequestDetail['response_view']>

// A partial or truncated capture is a different fact from a complete answer
// and is never presented without saying so.
export function answerStatusText(t: Translate, rv: AnswerView): string {
  const status = rv.status === 'partial'
    ? `${t('explorer.detailAnswerPartial')}${rv.reason ? ` · ${rv.reason}` : ''}`
    : t('explorer.detailAnswerComplete')
  return rv.truncated ? `${status} · ${t('explorer.detailAnswerTruncated')}` : status
}
