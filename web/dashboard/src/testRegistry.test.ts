import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test, type TestContext } from 'node:test'
import { fileURLToPath } from 'node:url'

const dashboard = fileURLToPath(new URL('../', import.meta.url))
const checker = join(dashboard, 'scripts/check-test-registry.ts')
const paths = 'src/a.test.ts src/nested/z.test.tsx'

function check(cwd: string, status: number, diagnostic: string): void {
  const result = spawnSync(process.execPath, ['--disable-warning=ExperimentalWarning', '--experimental-strip-types', checker], { cwd, encoding: 'utf8' })
  assert.ifError(result.error)
  assert.equal(result.status, status, result.stderr)
  assert.equal(result.stderr.trim(), diagnostic)
}

function fixture(t: TestContext, script: string): string {
  const root = mkdtempSync(join(tmpdir(), 'test-registry-'))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  mkdirSync(join(root, 'src/nested'), { recursive: true })
  for (const path of ['src/a.test.ts', 'src/nested/z.test.tsx', 'src/nested/helper.ts']) {
    writeFileSync(join(root, path), '')
  }
  writeFileSync(join(root, 'package.json'), JSON.stringify({ scripts: { test: script } }))
  return root
}

test('the dashboard test command registers every spec', () => check(dashboard, 0, ''))

test('the registry accepts literal nested spec paths and non-selecting options', (t) => {
  check(fixture(t, `node --test --experimental-strip-types --disable-warning=ExperimentalWarning ${paths}`), 0, '')
})

const invalidCommands = [
  [`node --experimental-strip-types ${paths}`, 'scripts.test must start with node --test'],
  [`vitest --test ${paths}`, 'scripts.test must start with node --test'],
  ['node --test', 'scripts.test needs at least one spec path'],
  [`node --test ${paths} --experimental-strip-types`, 'Unsupported or misplaced scripts.test option: --experimental-strip-types'],
  ['node --test ./src/a.test.ts', 'Invalid scripts.test spec path: ./src/a.test.ts'],
  ['node --test ../../e2e/astra/stub-api.test.ts', 'Invalid scripts.test spec path: ../../e2e/astra/stub-api.test.ts'],
  ['node --test src/nested/../a.test.ts', 'Invalid scripts.test spec path: src/nested/../a.test.ts'],
  ['node --test src/nested/helper.ts', 'Invalid scripts.test spec path: src/nested/helper.ts'],
  ['node --test src/ghost.test.ts', 'Not a regular spec file: src/ghost.test.ts'],
  ['node --test src/a.test.ts src/a.test.ts', 'Duplicate scripts.test path: src/a.test.ts'],
  ['node --test src/a.test.ts', 'Spec missing from scripts.test: src/nested/z.test.tsx'],
  ['node --test src/nested/z.test.tsx src/a.test.ts', 'Unsorted scripts.test: src/a.test.ts must precede src/nested/z.test.tsx'],
]

for (const flag of ['--test-shard=1/2', '--test-shard=2/2', '--test-name-pattern=a', '--test-skip-pattern=a', '--test-only', '--test-reporter=tapjunk', '--unknown']) {
  invalidCommands.push([`node --test ${flag} ${paths}`, `Unsupported or misplaced scripts.test option: ${flag}`])
}

for (const syntax of ['--test-reporter=tap;:', '&&', ';', '|', '&', '<', '>', '`:`', '$(:)', '"$x"', "';'", '\n', '\r', '*.test.ts', '\\']) {
  invalidCommands.push([`node --test src/a.test.ts ${syntax} src/nested/z.test.tsx`, 'scripts.test contains shell syntax or unsupported characters'])
}

for (const [script, diagnostic] of invalidCommands) {
  test(`the standalone checker rejects ${JSON.stringify(script)}`, (t) => {
    check(fixture(t, script), 1, diagnostic)
  })
}
