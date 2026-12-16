import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { cpSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { test, type TestContext } from 'node:test'
import { fileURLToPath } from 'node:url'

const dashboard = fileURLToPath(new URL('../', import.meta.url))
const pretest = JSON.parse(readFileSync(join(dashboard, 'package.json'), 'utf8')).scripts['pretest:browser']

// A disposable package with the real pre-hook and hook file. Its main script
// only leaves a marker, so a hook that stops refusing cannot recurse into this lane.
// It sits under node_modules so the hook resolves the real browser library.
function fixture(t: TestContext): string {
  const cache = join(dashboard, 'node_modules', '.cache')
  mkdirSync(cache, { recursive: true })
  const root = mkdtempSync(join(cache, 'browser-sandbox-'))
  t.after(() => rmSync(root, { recursive: true, force: true }))
  mkdirSync(join(root, 'scripts'))
  mkdirSync(join(root, 'browsers'))
  cpSync(join(dashboard, 'scripts/check-browser-sandbox.mjs'), join(root, 'scripts/check-browser-sandbox.mjs'))
  writeFileSync(join(root, 'scripts/started.mjs'), "import { writeFileSync } from 'node:fs'\nwriteFileSync('started', '')\n")
  writeFileSync(join(root, 'package.json'), JSON.stringify({ scripts: { 'pretest:browser': pretest, 'test:browser': 'node scripts/started.mjs' } }))
  return root
}

test('the plain browser command refuses before its main script when the sandboxed Chromium cannot start', (t: TestContext) => {
  const root = fixture(t)
  // No managed browser executable under this path, so the launch fails without starting one.
  const result = spawnSync('npm', ['run', 'test:browser'], {
    cwd: root, encoding: 'utf8', timeout: 60_000, env: { ...process.env, PLAYWRIGHT_BROWSERS_PATH: join(root, 'browsers') },
  })
  assert.ifError(result.error)
  assert.equal(result.status, 1, result.stderr)
  assert.match(result.stderr, /^FAIL test:browser: Chromium did not start with its sandbox \(browserType\.launch: Executable doesn't exist at /m)
  const lines = result.stderr.split('\n')
  assert.ok(lines.includes('Run the product gate instead: python3 scripts/quality/quality.py run dashboard-browser'))
  assert.ok(lines.includes('QUALITY_CHROMIUM_APPARMOR=1 makes the gate apply the local chrome AppArmor profile to that spec.'))
  assert.equal(existsSync(join(root, 'started')), false)
})
