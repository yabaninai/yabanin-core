import { useRef, useState } from 'react'
import { useTranslation } from 'react-i18next'
import { revealExchange, type RequestDetail } from '../api/requests'
import { readRequestDetailKey, useRequestViewFlight } from '../hooks/useRequestView'
import { requestBodyText } from './requestBodyText'
import { exchangeFailure, type ExchangeDenial, type ExchangeFailure } from './requestExchangeDenial.ts'
import { answerStatusText } from './answerStatusText'
import { modelChanged } from './requestModelComparison'

// Never substitute an earlier user turn when the final one is not text.
function question(raw: unknown): string | undefined {
  let body: unknown = raw
  if (typeof raw === 'string') {
    try { body = JSON.parse(raw) } catch { return requestBodyText(raw) }
  }
  if (!body || typeof body !== 'object' || !('messages' in body) || !Array.isArray(body.messages)) return requestBodyText(raw)
  const msg = [...body.messages].reverse().find(m => m?.role === 'user')
  return typeof msg?.content === 'string' ? msg.content : requestBodyText(raw)
}

// Parent keys this component to the exact selected row; closing the drawer,
// enabling privacy, or switching rows discards the disclosed content. A
// refusal names itself only: no fallback read, no other row selector.
export function RequestExchange({org, id, rowKeys, selection}: {
  org: string; id: string; rowKeys: string[]; selection: string
}) {
  const { t } = useTranslation()
  const [data, setData] = useState<RequestDetail | null>(null)
  const [failure, setFailure] = useState<ExchangeFailure | null>(null)
  const [busy, setBusy] = useState(false)
  const pending = useRef(false)
  const flight = useRequestViewFlight(selection, readRequestDetailKey)
  async function show() {
    if (pending.current) return
    const read = flight.start()
    if (!read) return
    pending.current = true
    setBusy(true); setFailure(null)
    try {
      // Only a row reaches setData: revealExchange rejects a malformed
      // grant and an answer that is not a row, like any transport failure.
      const result = await revealExchange(org, id, rowKeys, read.signal)
      if (read.current()) setData(result)
    } catch (e) {
      if (read.current()) setFailure(exchangeFailure(e))
    } finally {
      pending.current = false
      if (read.current()) setBusy(false)
    }
  }
  return <section className="flex flex-col gap-2" data-testid="request-exchange">
    <button type="button" className="btn-secondary self-start" disabled={busy}
      onClick={() => data ? setData(null) : void show()}>
      {busy ? t('states.loading') : data ? t('common.close') : t('explorer.showExchange')}
    </button>
    {failure?.kind === 'denied' && <DenialNotice denial={failure.denial} />}
    {failure?.kind === 'failed' && <span role="alert">{t('states.failedToLoad')}</span>}
    {data && <ExchangeDetails data={data} />}
  </section>
}

function DenialNotice({denial}: {denial: ExchangeDenial}) {
  const { t } = useTranslation()
  return <span role="alert" data-testid="exchange-denied">
    {denial === 'ambiguous' ? t('explorer.exchangeAmbiguous') : t('explorer.exchangeRetentionDisabled')}
  </span>
}

function ExchangeDetails({data}: {data: RequestDetail}) {
  const { t } = useTranslation()
  const sent = requestBodyText(data.upstream_request)
  const changedModel = modelChanged(data.model_requested, data.upstream_request)
  return <dl>
    <dt>{t('explorer.detailBodyNote')} · {t(changedModel ? 'explorer.detailSentChanged' : 'explorer.detailSent')}</dt>
    <dd>{sent !== undefined
      ? <pre data-testid="upstream-request-body" className="max-h-80 overflow-auto whitespace-pre-wrap break-all p-2 text-xs">{sent}</pre>
      : <span>{t('explorer.detailBodyNoteText')}</span>}</dd>
    <dt>{t('explorer.detailSent')}</dt><dd className="whitespace-pre-wrap break-words">{question(data.upstream_request) || '—'}</dd>
    <ExchangeAnswer rv={data.response_view} />
    <ExchangeResponse data={data} />
  </dl>
}

// The served answer keeps its capture status. A row without the processed
// envelope states that absence: the stored snapshot is not the served answer.
function ExchangeAnswer({rv}: {rv: RequestDetail['response_view']}) {
  const { t } = useTranslation()
  if (!rv) {
    return <>
      <dt>{t('explorer.detailAnswer')}</dt>
      <dd data-testid="exchange-answer-absent">{t('explorer.journeyAnswerAbsent')}</dd>
    </>
  }
  return <>
    <dt>{t('explorer.detailAnswer')}</dt>
    <dd data-testid="exchange-answer">
      <div className="flex flex-col gap-2">
        <span className="text-xs text-[color:var(--astra-text-muted)]" data-testid="exchange-answer-status">{answerStatusText(t, rv)}</span>
        {rv.content ? <pre data-testid="exchange-answer-content" className="max-h-80 overflow-auto whitespace-pre-wrap break-all p-2 text-xs">{rv.content}</pre> : null}
      </div>
    </dd>
  </>
}

// The stored response snapshot and the recorded tool calls. The snapshot is
// a collapsed secondary fact under its own label: the served answer is
// ExchangeAnswer's, and a row without that envelope says so instead.
function ExchangeResponse({data}: {data: RequestDetail}) {
  const { t } = useTranslation()
  const received = requestBodyText(data.upstream_response)
  return <>
    {received !== undefined && <dd><details>
      <summary>{t('explorer.detailModelResponse')}</summary>
      <pre className="max-h-80 overflow-auto whitespace-pre-wrap break-all p-2 text-xs">{received}</pre>
    </details></dd>}
    {!!data.tool_call_invocations?.length && <><dt>{t('explorer.detailToolCalls')}</dt><dd><ol>
      {data.tool_call_invocations.map(tc => <li key={tc.seq}><code>{tc.tool_name}</code>
        <pre className="whitespace-pre-wrap break-all">{tc.arguments}</pre></li>)}
    </ol></dd></>}
  </>
}
