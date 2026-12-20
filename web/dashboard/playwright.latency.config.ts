// Mounted Analytics Explorer with its latency-distribution section against
// the Vite dashboard; only the API boundary is answered with fixtures.
import { defineConfig } from '@playwright/test'

export default defineConfig({
  testDir: 'e2e-latency',
  workers: 1,
  use: { baseURL: 'http://127.0.0.1:5180', viewport: { width: 1440, height: 900 }, locale: 'en-US', launchOptions: { chromiumSandbox: true } },
  webServer: {
    command: 'npm run dev -- --host 127.0.0.1 --port 5180 --strictPort',
    url: 'http://127.0.0.1:5180',
  },
})
