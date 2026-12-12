#!/usr/bin/env bash
# dashboard-browser.sh — dashboard component suites in real Chromium.
#
# Runs the suites registered in web/dashboard/package.json "test:browser":
# node:test files that mount real dashboard components over the Playwright
# library. They are kept out of `npm test`, which must stay runnable without
# a browser runtime; the `full` profile runs them through this gate, which
# needs Chromium.
#
# The gate is MANDATORY when selected. A browser that cannot launch is a
# failure naming the owner action, never a skip, and a test that skipped
# itself or is marked todo fails the gate too — coverage must not disappear
# quietly. Each registered spec runs separately so its TAP report can prove
# that the particular file ran tests rather than Node's empty-file placeholder.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"

# Every refusal names itself on stderr and exits 1.
fail() {
  echo "FAIL dashboard-browser gate: $1" >&2
  exit 1
}

# Success is silent. On failure the launcher's first line names the cause
# (not installed, or installed but unable to start) instead of a bare exit.
if ! (cd web/dashboard && node -e '
  const { chromium } = require("@playwright/test");
  chromium.launch()
    .then(browser => browser.close())
    .catch(error => { console.error(String(error?.message ?? error).split("\n")[0]); process.exit(1); });
') >/dev/null; then
  fail "Chromium did not launch (owner: npx --prefix web/dashboard playwright install chromium)."
fi

python3 scripts/quality/dashboard_browser_runner.py
status=$?
[ "$status" -eq 0 ] || fail "browser spec runner failed (exit $status)"
