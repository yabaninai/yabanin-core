import { defineConfig } from '@playwright/test'

export default defineConfig({
  testDir: 'e2e-routing-flow',
  workers: 1,
  use: { baseURL: 'http://127.0.0.1:5179', viewport: { width: 1440, height: 900 }, launchOptions: { chromiumSandbox: true } },
  webServer: {
    command: 'npm run dev -- --host 127.0.0.1 --port 5179 --strictPort',
    url: 'http://127.0.0.1:5179',
  },
})
