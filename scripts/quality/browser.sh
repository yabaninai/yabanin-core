#!/usr/bin/env bash
# browser.sh — NEXT-06 trusted browser gate runner.
#
# Dependencies and browser runtime must be installed separately. This required
# gate fails closed when they are absent.
set -uo pipefail
cd "$(git rev-parse --show-toplevel)"

# 1) Browser dependencies are owned by the dashboard npm project.
if ! (cd web/dashboard && node -e "require.resolve('@playwright/test')") >/dev/null 2>&1; then
  echo "FAIL browser gate: @playwright/test is not installed (npm ci --prefix web/dashboard)."
  exit 1
fi

# 2) The chromium binary managed by Playwright must be present.
if ! (cd web/dashboard && node -e '
  const { chromium } = require("@playwright/test");
  const fs = require("fs");
  let p;
  try { p = chromium.executablePath(); } catch { process.exit(1); }
  process.exit(fs.existsSync(p) ? 0 : 1);
' ) >/dev/null 2>&1; then
  echo "FAIL browser gate: chromium is not installed (web/dashboard: npm exec playwright install chromium)."
  exit 1
fi

# Artifacts (traces/screenshots/report) go to the isolated run directory provided
# by the quality runner (QUALITY_BROWSER_OUT), else a gitignored fallback.
out="${QUALITY_BROWSER_OUT:-artifacts/quality-browser}"
mkdir -p "$out"

if preview_output=$(env -u RULE_PREVIEW_COMPONENT npm --prefix web/dashboard run test:rule-preview 2>&1); then
  printf '%s\n' "$preview_output"
else
  result=$?
  printf '%s\n' "$preview_output"
  exit "$result"
fi
printf '%s\n' "$preview_output" | python3 scripts/quality/check_rule_preview_tap.py || exit 1
