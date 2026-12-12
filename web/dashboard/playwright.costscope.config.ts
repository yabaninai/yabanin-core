// Mounted Cost/shell scope regressions. Uses the real Vite dashboard and real
// React scope store; only the API boundary is supplied with synthetic fixtures.
import { defineConfig } from '@playwright/test'

export default defineConfig({
  testDir: 'e2e-costscope',
  timeout: 30_000,
  expect: { timeout: 5_000 },
  fullyParallel: false,
  workers: 1,
  retries: 0,
  reporter: [['list']],
  use: {
    baseURL: 'http://127.0.0.1:5178',
    locale: 'en-US',
    launchOptions: { chromiumSandbox: true },
  },
  projects: [{ name: 'chromium', use: { browserName: 'chromium', viewport: { width: 1280, height: 800 } } }],
  webServer: {
    command: 'npm run dev -- --host 127.0.0.1 --port 5178 --strictPort',
    url: 'http://127.0.0.1:5178',
    reuseExistingServer: !process.env.CI,
    timeout: 30_000,
  },
})
