// The routing map's warning labels and detail, executed against the real
// locale bundles and the Go vocabulary this UI mirrors. The JSX views that
// render them cannot run under the node strip-types harness; their wiring to
// this module is pinned in pages/routingMapStates.test.ts.
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { describe, it } from 'node:test'
import i18next from 'i18next'

import { ROUTING_WARNING_CODES, type RoutingMapWarning } from '../api/routing.ts'
import { warningDetail, warningIdentity, warningLabel, warningLabelKey, type Translator } from './routingWarnings.ts'

const here = dirname(fileURLToPath(import.meta.url))
const repoRoot = join(here, '..', '..', '..', '..')
const LOCALES = ['en', 'ja', 'ko', 'hi', 'id', 'pt-BR', 'es', 'ar'] as const

type Bundle = Record<string, unknown>

function readLocale(locale: (typeof LOCALES)[number]): string {
  return readFileSync(join(here, '..', 'i18n', `${locale}.json`), 'utf8')
}

function loadBundle(locale: (typeof LOCALES)[number]): Bundle {
  return JSON.parse(readLocale(locale)) as Bundle
}

// Hand-copied from routingMap.warnOverlap in each bundle: the expected
// rendered text, not a value re-read by the assertion.
const OVERLAP_COPY = {
  en: 'Overlapping rules',
  ja: '重複するルール',
  ko: '겹치는 규칙',
  hi: 'अतिव्यापी नियम',
  id: 'Aturan tumpang tindih',
  'pt-BR': 'Regras sobrepostas',
  es: 'Reglas superpuestas',
  ar: 'قواعد متداخلة',
} as const

// The server's overlap warning on the wire (pkg/adminstore/routing_map.go):
// the source rule and a bounded peer count, no target.
const OVERLAP: RoutingMapWarning = {
  code: 'rule_overlap', scope: 'rule', source: 'ab0a416b-305f-4986-a726-8a9bc392cb62', peer_count: 2,
  message: 'routing rule "ab0a416b-305f-4986-a726-8a9bc392cb62" shares its match expression with other enabled rules (peer_count: 2); the engine evaluates rules highest-priority first and stops at the first match, so at most one of them routes any request',
}

// Hand-copied from routingMap.warnOverlapDetail in each bundle with the
// peer count 2 in place of {{peers}}.
const OVERLAP_DETAIL_COPY = {
  en: 'Shares its match expression with other enabled rules (2 found). The engine evaluates rules highest-priority first and stops at the first match, so at most one of them routes any request.',
  ja: '他の有効なルールと同じ一致式を持っています（2 件）。ルールエンジンは優先度の高いルールから順に評価し、最初に一致した時点で止めるため、リクエストをルーティングできるのはそのうち最大 1 件です。',
  ko: '다른 활성 규칙과 같은 일치 식을 공유합니다(2개 확인됨). 규칙 엔진은 우선순위가 높은 규칙부터 평가하고 첫 번째 일치에서 멈추므로, 요청을 라우팅하는 규칙은 최대 1개입니다.',
  hi: 'यह नियम अन्य सक्रिय नियमों के साथ अपनी मैच अभिव्यक्ति साझा करता है (कुल 2)। नियम इंजन सबसे अधिक प्राथमिकता वाले नियम से मूल्यांकन शुरू करता है और पहली मैच पर रुक जाता है, इसलिए इनमें से अधिकतम एक नियम ही किसी रिक्वेस्ट को रूट करता है।',
  id: 'Berbagi ekspresi pencocokan dengan aturan aktif lain (2 ditemukan). Mesin aturan mengevaluasi aturan dengan prioritas tertinggi lebih dulu dan berhenti pada kecocokan pertama, sehingga maksimal satu aturan yang merutekan permintaan apa pun.',
  'pt-BR': 'Compartilha sua expressão de correspondência com outras regras habilitadas (2 no total). O motor de regras avalia as regras pela prioridade mais alta primeiro e para na primeira correspondência, então no máximo uma delas roteia qualquer solicitação.',
  es: 'Comparte su expresión de coincidencia con otras reglas habilitadas (2 en total). El motor de reglas evalúa las reglas empezando por la de mayor prioridad y se detiene en la primera coincidencia, por lo que como máximo una de ellas enruta cualquier solicitud.',
  ar: 'تشارك هذه القاعدة تعبير المطابقة مع قواعد مُفعَّلة أخرى (تم العثور على 2). يقيّم محرك القواعد القواعد بدءًا من الأولوية الأعلى ويتوقف عند أول تطابق، لذا تقوم قاعدة واحدة على الأكثر بتوجيه أي طلب.',
} as const

// How each bundle bounds the group. The engine takes the first match among
// ALL enabled rules, so a higher-priority rule can leave none of these rules
// ever selected: "at most one" is true, "exactly one" is not.
const OVERLAP_BOUND = {
  en: 'at most one',
  ja: '最大 1 件',
  ko: '최대 1개',
  hi: 'अधिकतम एक',
  id: 'maksimal satu',
  'pt-BR': 'no máximo uma',
  es: 'como máximo una',
  ar: 'قاعدة واحدة على الأكثر',
} as const

// A translator resolving dotted keys through one real bundle, as the pages'
// t() does, and interpolating {{name}} from the values; a key the bundle
// lacks returns the app's loud [missing:] marker.
function translatorFor(locale: (typeof LOCALES)[number]): Translator {
  const bundle = loadBundle(locale)
  return (key: string, values?: Record<string, number>): string => {
    let v: unknown = bundle
    for (const part of key.split('.')) {
      if (v === null || typeof v !== 'object') return `[missing:${key}]`
      v = (v as Record<string, unknown>)[part]
    }
    if (typeof v !== 'string') return `[missing:${key}]`
    return v.replace(/\{\{(\w+)\}\}/g, (_match, name: string) => String(values?.[name] ?? `[missing:${name}]`))
  }
}

describe('routing warning labels', () => {
  it('rule_overlap is labeled by the warnOverlap copy in every locale', () => {
    assert.equal(warningLabelKey('rule_overlap'), 'routingMap.warnOverlap')
    for (const locale of LOCALES) {
      assert.equal(warningLabel('rule_overlap', translatorFor(locale)), OVERLAP_COPY[locale], locale)
    }
  })

  it('every code the UI knows renders a localized label in every locale', () => {
    for (const code of ROUTING_WARNING_CODES) {
      for (const locale of LOCALES) {
        const label = warningLabel(code, translatorFor(locale))
        assert.ok(label !== code && label !== '' && !label.startsWith('[missing:'), `${locale} ${code} renders "${label}"`)
      }
    }
  })

  it('an unlabeled code stays raw data and never reaches the translator', () => {
    let lookups = 0
    const t = (key: string): string => {
      lookups++
      return `[missing:${key}]`
    }
    for (const code of ['brand_new_code', 'rule_overlapx', 'RULE_OVERLAP', ' rule_overlap']) {
      assert.equal(warningLabelKey(code), code)
      assert.equal(warningLabel(code, t), code)
    }
    assert.equal(lookups, 0, 'a raw code is shown verbatim, not looked up')
  })

  it('a code named after an inherited Object property is not a label', () => {
    // A plain lookup of the label map resolves these through Object.prototype.
    const never = (key: string): string => assert.fail(`the raw code reached the translator as ${typeof key}`)
    for (const code of ['toString', 'constructor', '__proto__', 'hasOwnProperty', 'valueOf']) {
      assert.equal(warningLabelKey(code), code)
      assert.equal(warningLabel(code, never), code)
    }
  })

  it('the overlap label belongs to rule_overlap alone', () => {
    const t = translatorFor('en')
    assert.equal(warningLabel('rule_target_missing', t), 'Missing target')
    assert.equal(warningLabel('rule_target_disabled', t), 'Disabled target')
    assert.equal(warningLabel('chain_cycle', t), 'Cycle in chain')
  })
})

describe('routing warning detail', () => {
  it('the overlap detail is rendered from the peer count in every locale, never the English server message', () => {
    for (const locale of LOCALES) {
      const detail = warningDetail(OVERLAP, translatorFor(locale))
      assert.equal(detail, OVERLAP_DETAIL_COPY[locale], locale)
      assert.notEqual(detail, OVERLAP.message, `${locale}: the server diagnostic is not the UI detail`)
    }
    for (const locale of LOCALES.slice(1)) {
      const detail = warningDetail(OVERLAP, translatorFor(locale))
      assert.equal(detail.includes('share'), false, `${locale}: no English sentence leaks into the detail`)
    }
  })

  it('the peer count the server sent is the one every locale shows, one peer included', () => {
    for (const peers of [1, 7]) {
      for (const locale of LOCALES) {
        const detail = warningDetail({ ...OVERLAP, peer_count: peers }, translatorFor(locale))
        assert.equal(detail, OVERLAP_DETAIL_COPY[locale].replace('2', String(peers)), `${locale} (${peers})`)
      }
    }
  })

  it('every locale bounds the group at one routing rule and never promises exactly one', () => {
    for (const locale of LOCALES) {
      const detail = warningDetail(OVERLAP, translatorFor(locale))
      assert.ok(detail.includes(OVERLAP_BOUND[locale]), `${locale}: "${detail}" states the bound`)
    }
  })

  it('the real i18next renders that detail from each bundle', async () => {
    for (const locale of LOCALES) {
      const i18n = i18next.createInstance()
      await i18n.init({ lng: locale, resources: { [locale]: { translation: loadBundle(locale) } }, interpolation: { escapeValue: false } })
      assert.equal(warningDetail(OVERLAP, i18n.t), OVERLAP_DETAIL_COPY[locale], locale)
    }
  })

  it('every bundle carries the detail exactly once, with the count placeholder, translated', () => {
    // Compared as the bundles hold them, against the English bundle's own
    // text — not against the interpolated copy above.
    const detailOf = (locale: (typeof LOCALES)[number]): unknown => (loadBundle(locale).routingMap as Record<string, unknown>).warnOverlapDetail
    const seen = new Set<string>([detailOf('en') as string])
    for (const locale of LOCALES) {
      // Counted on the raw text: parsing would keep only the last duplicate.
      assert.equal((readLocale(locale).match(/"warnOverlapDetail"/g) ?? []).length, 1, `${locale} defines routingMap.warnOverlapDetail exactly once`)
      const copy = detailOf(locale)
      assert.equal(typeof copy, 'string', `${locale} has routingMap.warnOverlapDetail`)
      assert.deepEqual((copy as string).match(/\{\{\w+\}\}/g), ['{{peers}}'], `${locale} interpolates exactly the peer count`)
      if (locale !== 'en') {
        assert.equal(seen.has(copy as string), false, `${locale} is its own translation, not a copy of another locale`)
        seen.add(copy as string)
      }
    }
  })

  it('every other code, an unknown code and an overlap without its count show the server message verbatim', () => {
    const t = translatorFor('ja')
    const message = 'routing rule "r1" targets nonexistent model "ghost"'
    const codes = [...ROUTING_WARNING_CODES.filter(code => code !== 'rule_overlap'), 'brand_new_code']
    for (const code of codes) {
      assert.equal(warningDetail({ code, scope: 'rule', source: 'r1', target: 'ghost', message }, t), message, code)
    }
    for (const peer_count of [undefined, 0, -1, NaN, '2']) {
      assert.equal(warningDetail({ ...OVERLAP, peer_count } as RoutingMapWarning, t), OVERLAP.message, `peer_count ${String(peer_count)}`)
    }
  })
})

describe('routing warning identity', () => {
  it('an overlap row is its source alone — a peer rule id is never drawn as a target', () => {
    // Rule ids are UUIDs and model names are free text, so a live model can
    // be named exactly like the peer rule an overlap is about.
    const overlap: RoutingMapWarning = { ...OVERLAP, peer_count: 1 }
    assert.equal(warningIdentity(overlap), overlap.source)
  })

  it('a warning that names a routing target keeps `source → target`', () => {
    const targeted: RoutingMapWarning = { code: 'rule_target_missing', scope: 'rule', source: 'r1', target: 'ghost', message: '' }
    assert.equal(warningIdentity(targeted), 'r1 → ghost')
  })
})

describe('routing warning vocabulary is the server vocabulary', () => {
  it('ROUTING_WARNING_CODES equals the Warn* constants of pkg/adminstore/routing_map.go', () => {
    const go = readFileSync(join(repoRoot, 'pkg', 'adminstore', 'routing_map.go'), 'utf8')
    const server = [...go.matchAll(/^\s*Warn\w+\s*=\s*"([\w-]+)"/gm)].map(m => m[1])
    assert.deepEqual([...ROUTING_WARNING_CODES].sort(), server.sort(),
      'a warning code the server emits must have a label here (it would otherwise render as a raw code)')
  })
})
