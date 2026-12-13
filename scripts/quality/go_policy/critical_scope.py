# SPDX-License-Identifier: Apache-2.0
"""Bind critical checks to changed production declarations, not file counts."""
from collections import Counter
from fnmatch import fnmatchcase
import os
from pathlib import Path
import tempfile

import critical_conservative as conservative
import policy
import source

MODE_ENV = 'CRITICAL_SCOPE_SELECTOR'
LEGACY = 'legacy'
CONSERVATIVE = 'conservative'
LEGACY_DEBT = {}


def record_legacy_debt(package, functions, selected):
    """Keep untouched baseline functions visible as non-blocking debt."""
    enforced = {(row['file'], row['name'], row['hash']) for row in selected}
    LEGACY_DEBT[package] = [row for row in functions
                            if (row['file'], row['name'], row['hash']) not in enforced]


def selector_mode():
    """Active selector variant: conservative by default; `legacy` is the
    explicit emergency override; unknown values fail closed."""
    value = os.environ.get(MODE_ENV, CONSERVATIVE)
    if value not in (LEGACY, CONSERVATIVE):
        raise ValueError('Unknown ' + MODE_ENV + ' value: ' + value)
    return value


def selection_evidence():
    """Binding evidence of the last conservative selection, for reports."""
    return conservative.EVIDENCE['packages']


def is_critical(path, patterns):
    return path.endswith('.go') and any(fnmatchcase(path, glob) for glob in patterns)


def packages(root, base, patterns):
    changed = source.changes(root, base)
    return sorted({str(Path(p).parent) for p in changed if is_critical(p, patterns)})


def package_files(root, package):
    return [p for p in source.files(root) if str(Path(p).parent) == package and
            p.endswith('.go') and not p.endswith('_test.go') and (root / p).is_file()]


def test_contracts(side):
    return Counter((u['name'], u['hash']) for path in side.tests
                   for u in side.files[path]['units'])


def declarations(side):
    return Counter(u['hash'] for path in side.production for u in side.declarations(path))


def changed_functions(root, baseline, package, helper, config):
    modes = config.get('build_tags')
    current, previous = conservative.scan_sides(root, baseline, package, helper, modes, config)
    selection = conservative.Selection(package)
    conservative.match_functions(previous, current, selection)
    conservative.guard_production_modes(previous, current, modes, selection)
    force = declarations(current) != declarations(previous) or test_contracts(current) != test_contracts(previous)
    rows = current.functions() if force else list(selection.rows.values())
    record_legacy_debt(package, current.functions(), rows)
    if force and not rows:
        raise ValueError('Critical declaration/test change needs explicit consumer coverage: ' + package)
    return rows


def function_rows(units_by_file):
    """Flatten named production units with their source paths."""
    return [dict(unit, file=path) for path, units in units_by_file.items()
            for unit in units if unit['name']]


def targets(root, base, config):
    LEGACY_DEBT.clear()
    conservative.reset_selection()
    mode = selector_mode()
    selected, changes = selected_packages(root, base, config, mode)
    if not selected:
        return {}
    return select_targets(root, base, config, mode, selected, changes)


def selected_packages(root, base, config, mode):
    """Resolve changed critical packages through the configured selector."""
    if mode == CONSERVATIVE:
        selected = conservative.packages(root, base, config['critical_paths'])
        return selected, source.changes(root, base)
    return packages(root, base, config['critical_paths']), None


def select_targets(root, base, config, mode, selected, changes):
    if mode == CONSERVATIVE:
        # One absolute unit budget per selected package starts BEFORE the
        # shared baseline archive, so selection startup is charged; the
        # same deadline covers current/baseline scans, coverage
        # verification and, after banking, the package's unit phase.
        for package in selected:
            conservative.shared_deadline(package, conservative.unit_budget(config))
    result = {}
    with tempfile.TemporaryDirectory(prefix='yabanin-critical-base-') as tmp:
        baseline = Path(tmp)
        source.archive(root, base, baseline)
        if mode == CONSERVATIVE:
            # Charge the one shared archive to every selected package, then
            # bank each remainder while another package's selector work runs.
            conservative.pause_started_unit_budgets()
        for package in selected:
            rows = select_package(root, baseline, package, config, mode, changes)
            if rows:
                result[package] = rows
    if mode == CONSERVATIVE:
        conservative.widen_cross_package(root, config, policy.HERE / 'units.go', result)
        refresh_legacy_debt(result)
        conservative.verify_lost_baseline(root, base, config)
        # Bank every started package's remainder — no-rewrite packages and
        # cross-package consumers included — so no deadline keeps running
        # through other packages' execution; each package resumes its own
        # remainder in its unit phase instead of a fresh budget.
        conservative.pause_started_unit_budgets()
    return result


def refresh_legacy_debt(selected):
    """Exclude every function widened into enforcement from the debt report."""
    for package, rows in selected.items():
        current = conservative.RUNS[package][1]
        if current is not None:
            record_legacy_debt(package, current.functions(), rows)


def select_package(root, baseline, package, config, mode, changes):
    """Select one package while preserving its shared verification budget."""
    if not package_files(root, package):
        return []
    conservative.resume_unit_deadline(package, conservative.unit_budget(config))
    try:
        if mode == LEGACY:
            return changed_functions(root, baseline, package, policy.HERE / 'units.go', config)
        rows = conservative.changed_functions(
            root, baseline, package, policy.HERE / 'units.go',
            changes, config.get('build_tags'), config)
        current = conservative.RUNS[package][1]
        if current is not None:
            record_legacy_debt(package, current.functions(), rows)
        return rows
    finally:
        conservative.pause_unit_budget(package)
