// npm's pretest:browser hook. One registered spec launches Chromium with its
// sandbox, which a plain run cannot start where AppArmor confines user
// namespaces; the product gate can (QUALITY_CHROMIUM_APPARMOR=1). Refuse with
// that route instead of cancelling every test of the spec.
const { chromium } = await import('@playwright/test')

let failure
try {
  const browser = await chromium.launch({ chromiumSandbox: true })
  await browser.close()
} catch (error) {
  failure = error
}
if (failure) {
  const cause = String(failure?.message ?? failure).split('\n')[0]
  console.error(`FAIL test:browser: Chromium did not start with its sandbox (${cause}).`)
  console.error('Run the product gate instead: python3 scripts/quality/quality.py run dashboard-browser')
  console.error('QUALITY_CHROMIUM_APPARMOR=1 makes the gate apply the local chrome AppArmor profile to that spec.')
  process.exit(1)
}
