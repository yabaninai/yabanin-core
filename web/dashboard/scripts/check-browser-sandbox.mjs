// The plain npm command cannot apply the chrome AppArmor profile to the one
// spec that launches Chromium sandboxed; the per-spec product gate can.
const { chromium } = await import('@playwright/test')

let browser
try {
  browser = await chromium.launch({ chromiumSandbox: true })
} catch (error) {
  const cause = String(error?.message ?? error).split('\n')[0]
  console.error(`FAIL test:browser: Chromium did not start with its sandbox (${cause}).`)
  console.error('Run the product gate instead: python3 scripts/quality/quality.py run dashboard-browser')
  console.error('QUALITY_CHROMIUM_APPARMOR=1 makes the gate apply the local chrome AppArmor profile to that spec.')
  process.exit(1)
}
await browser.close()
