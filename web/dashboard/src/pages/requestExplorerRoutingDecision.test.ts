import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { dirname, join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { describe, it } from 'node:test'

// Show the rule identity only when the request's recorded decision supplies it.

const here = dirname(fileURLToPath(import.meta.url))
const page = readFileSync(join(here, 'RequestExplorerPage.tsx'), 'utf8')
const model = readFileSync(join(here, '..', 'lib', 'requestJourney.ts'), 'utf8')

describe('RequestExplorerPage routing rule identity (CORE-TRACE-04)', () => {
  it('the view model accepts the rule ref (id + version) from routing_decision', () => {
    assert.match(
      model,
      /rule\?: \{ id\?: string; version\?: string \}/,
      'the parsed decision must accept the rule ref (id + version) verbatim',
    )
    // Execution-level proof (stronger than any regex): the rule-ref
    // round-trip is pinned in src/lib/requestJourney.test.ts
    // ('parseStoredDecision: rule ref (id + version) round-trips verbatim').
  })

  it('shows a rule chip (short id + version) with the FULL id in the tooltip', () => {
    // Tooltip carries the complete uuid — two same-name rules stay
    // distinguishable without opening anything else.
    assert.match(page, /title=\{`rule \$\{ruleID\}\$\{version\}`\}/, 'full-id tooltip')
    // Short id on screen (first 8 chars) + content version, mono chip.
    assert.match(page, /ruleID\.length > 8 \? ruleID\.slice\(0, 8\) : ruleID/, 'short-id derivation')
    assert.match(page, /rule \{short\}\{version\}/, 'chip text renders short id + version')
  })

  it('never fabricates an identity: absent ref renders no chip', () => {
    assert.match(page, /if \(!ruleID\) return null/, 'absent ref must render no chip at all')
    // Version is optional-honest: no "v" invented for an empty ref.
    assert.match(
      page,
      /typeof d\.rule\?\.version === 'string' && d\.rule\.version \? ` · v\$\{d\.rule\.version\}` : ''/,
      'version suffix only when actually present',
    )
  })

  it('chip uses Astra tokens only (no hardcoded colors)', () => {
    const chip = page.slice(page.indexOf('title={`rule ${ruleID}${version}`}') - 200, page.indexOf('rule {short}{version}') + 40)
    assert.ok(chip.length > 100, 'chip block located')
    assert.match(chip, /var\(--astra-rule-strong\)/, 'border via Astra token')
    assert.match(chip, /var\(--astra-text-muted\)/, 'text via Astra token')
    assert.match(chip, /var\(--astra-font-code\)/, 'mono via Astra token')
    assert.doesNotMatch(chip, /#[0-9a-fA-F]{3,8}\b/, 'no hardcoded hex in the chip')
  })

  it('an unreadable stored decision renders the raw stored string, never a guess', () => {
    // A parse failure leaves the original column visible.
    assert.match(page, /j\.decision\.parseFailed/, 'the page keys on the model parse state')
    assert.match(page, /\{d\.routing_decision\}/, 'the raw stored decision string is displayed verbatim')
  })
})
