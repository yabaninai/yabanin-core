import assert from 'node:assert/strict'
import { spawnSync } from 'node:child_process'
import { mkdtempSync, rmSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { test, type TestContext } from 'node:test'
import { fileURLToPath } from 'node:url'

const dashboard = fileURLToPath(new URL('../', import.meta.url))

test('the plain browser command refuses before any spec when the sandboxed Chromium cannot start', (t: TestContext) => {
  // No browser executable under this path, so the sandboxed launch fails on every host.
  const browsers = mkdtempSync(join(tmpdir(), 'browser-sandbox-'))
  t.after(() => rmSync(browsers, { recursive: true, force: true }))
  // The spawned command is the developer entry point, not a nested test run:
  // a child inheriting Node's test context runs no spec and exits 0.
  const env = { ...process.env, PLAYWRIGHT_BROWSERS_PATH: browsers }
  delete env.NODE_TEST_CONTEXT
  const result = spawnSync('npm', ['run', 'test:browser'], { cwd: dashboard, encoding: 'utf8', timeout: 120_000, env })
  assert.ifError(result.error)
  assert.equal(result.status, 1, result.stderr)
  assert.match(result.stderr, /FAIL test:browser: Chromium did not start with its sandbox \(/)
  assert.match(result.stderr, /python3 scripts\/quality\/quality\.py run dashboard-browser/)
  assert.doesNotMatch(result.stdout, /# tests \d/)
})
