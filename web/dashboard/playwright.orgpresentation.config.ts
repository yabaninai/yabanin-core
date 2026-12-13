// The Go stand serves the built dashboard and API on one origin. Run with
// go test -tags integration -run TestCV03OrgPresentationBrowserAcceptance ./services/admin/handlers/ -count=1 -timeout 20m
import { defineConfig } from '@playwright/test'
import { join } from 'node:path'

const baseURL = process.env.CV03_BASE_URL
const artifacts = process.env.CV03_ARTIFACTS
const fixture = process.env.CV03_FIXTURE
if (!baseURL || !artifacts || !fixture) {
  throw new Error([
    'CV03_BASE_URL/CV03_ARTIFACTS/CV03_FIXTURE are not set — this suite runs through the Go stand:',
    '  cd web/dashboard && npm run build   # real artifact first',
    '  go test -tags integration -run TestCV03OrgPresentationBrowserAcceptance ./services/admin/handlers/ -count=1 -timeout 20m',
  ].join('\n'))
}

export default defineConfig({
  testDir: 'e2e-orgpresentation',
  timeout: 60_000,
  expect: { timeout: 10_000 },
  fullyParallel: false,
  workers: 1,
  retries: 0,
  reporter: [['list']],
  // Playwright clears its output directory at startup. The stand owns the parent.
  outputDir: join(artifacts, 'playwright'),
  use: {
    baseURL,
    trace: 'off',
    screenshot: 'off',
    video: 'off',
    locale: 'en-US',
  },
  projects: [
    { name: 'chromium', use: { viewport: { width: 1280, height: 800 } } },
  ],
})
