// The Go stand serves the built dashboard and API on one origin. Run with
// go test -tags integration -run TestCV02RequestJourneyBrowserAcceptance ./services/admin/handlers/ -count=1 -timeout 15m
import { defineConfig } from '@playwright/test'

const baseURL = process.env.CV02_BASE_URL
const artifacts = process.env.CV02_ARTIFACTS
if (!baseURL || !artifacts) {
  throw new Error([
    'CV02_BASE_URL/CV02_ARTIFACTS are not set — this suite runs through the Go stand:',
    '  cd web/dashboard && npm run build   # real artifact first',
    '  go test -tags integration -run TestCV02RequestJourneyBrowserAcceptance ./services/admin/handlers/ -count=1 -timeout 15m',
  ].join('\n'))
}

export default defineConfig({
  testDir: 'e2e-journey',
  timeout: 60_000,
  expect: { timeout: 10_000 },
  fullyParallel: false,
  workers: 1,
  retries: 0,
  // Playwright prefixes each top-level spec title with its file name.
  grepInvert: /(?:^|[/\s])journey\.spec\.ts AC-NARROW-(?:SERVED|BLOCKED)(?:\s|$)/,
  reporter: [['list']],
  outputDir: artifacts,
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
