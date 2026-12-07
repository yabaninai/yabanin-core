# SPDX-License-Identifier: Apache-2.0
"""Bind critical checks to changed production declarations, not file counts."""
from collections import Counter
from fnmatch import fnmatchcase
import os
from pathlib import Path
import tempfile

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
    import critical_conservative
    return critical_conservative.EVIDENCE['packages']


def is_critical(path, patterns):
    return path.endswith('.go') and any(fnmatchcase(path, glob) for glob in patterns)


def packages(root, base, patterns):
    changed = source.changes(root, base)
    return sorted({str(Path(p).parent) for p in changed if is_critical(p, patterns)})


def package_files(root, package):
    return [p for p in source.files(root) if str(Path(p).parent) == package and
            p.endswith('.go') and not p.endswith('_test.go') and (root / p).is_file()]


def test_contracts(root, paths, helper):
    selected = [p for p in paths if p.endswith('_test.go') and (root / p).is_file()]
    units = policy.unit_maps(root, selected, helper)
    return Counter((u['name'], u['hash']) for rows in units.values() for u in rows)


def tests_changed(root, baseline, package, helper):
    current = [p for p in source.files(root) if str(Path(p).parent) == package]
    previous = [p.relative_to(baseline).as_posix() for p in (baseline / package).glob('*_test.go')]
    return test_contracts(root, current, helper) != test_contracts(baseline, previous, helper)


def declarations(units):
    return Counter(u['hash'] for rows in units.values() for u in rows if not u['name'])


def changed_rows(current, old, all_functions):
    rows = []
    for path, units in current.items():
        for unit in units:
            known = old[unit['hash']] > 0
            if unit['name'] and (all_functions or not known):
                rows.append(dict(unit, file=path))
            if known:
                old[unit['hash']] -= 1
    return rows


def changed_functions(root, baseline, package, helper):
    paths = package_files(root, package)
    current = policy.unit_maps(root, paths, helper)
    old_paths = [p.relative_to(baseline).as_posix() for p in (baseline / package).glob('*.go')
                 if not p.name.endswith('_test.go')]
    previous = policy.unit_maps(baseline, old_paths, helper)
    old = Counter(u['hash'] for units in previous.values() for u in units)
    force = declarations(current) != declarations(previous) or tests_changed(root, baseline, package, helper)
    rows = changed_rows(current, old, force)
    record_legacy_debt(package, function_rows(current), rows)
    if force and not rows:
        raise ValueError('Critical declaration/test change needs explicit consumer coverage: ' + package)
    return rows


def function_rows(units_by_file):
    """Flatten named production units with their source paths."""
    return [dict(unit, file=path) for path, units in units_by_file.items()
            for unit in units if unit['name']]


def targets(root, base, config):
    LEGACY_DEBT.clear()
    mode = selector_mode()
    selected, changes = selected_packages(root, base, config, mode)
    if not selected:
        return {}
    return select_targets(root, base, config, mode, selected, changes)


def selected_packages(root, base, config, mode):
    """Resolve changed critical packages through the configured selector."""
    if mode == CONSERVATIVE:
        import critical_conservative
        selected = critical_conservative.packages(root, base, config['critical_paths'])
        return selected, source.changes(root, base)
    return packages(root, base, config['critical_paths']), None


def select_targets(root, base, config, mode, selected, changes):
    if mode == CONSERVATIVE:
        import critical_conservative
        critical_conservative.reset_selection()
    if mode == CONSERVATIVE:
        # One absolute unit budget per selected package starts BEFORE the
        # shared baseline archive, so selection startup is charged; the
        # same deadline covers current/baseline scans, coverage
        # verification and, after banking, the package's unit phase.
        for package in selected:
            critical_conservative.shared_deadline(
                package, critical_conservative.unit_budget(config))
    result = {}
    with tempfile.TemporaryDirectory(prefix='yabanin-critical-base-') as tmp:
        baseline = Path(tmp)
        source.archive(root, base, baseline)
        if mode == CONSERVATIVE:
            # Charge the one shared archive to every selected package, then
            # bank each remainder while another package's selector work runs.
            critical_conservative.pause_started_unit_budgets()
        for package in selected:
            rows = select_package(root, baseline, package, config, mode, changes)
            if rows:
                result[package] = rows
    if mode == CONSERVATIVE:
        critical_conservative.widen_cross_package(root, config, policy.HERE / 'units.go',
                                                  result)
        refresh_legacy_debt(result)
        critical_conservative.verify_lost_baseline(root, base, config)
        # Bank every started package's remainder — no-rewrite packages and
        # cross-package consumers included — so no deadline keeps running
        # through other packages' execution; each package resumes its own
        # remainder in its unit phase instead of a fresh budget.
        critical_conservative.pause_started_unit_budgets()
    return result


def refresh_legacy_debt(selected):
    """Exclude every function widened into enforcement from the debt report."""
    import critical_conservative
    for package, rows in selected.items():
        current = critical_conservative.RUNS[package][1]
        if current is not None:
            record_legacy_debt(package, current.functions(), rows)


def select_package(root, baseline, package, config, mode, changes):
    """Select one package while preserving its shared verification budget."""
    if not package_files(root, package):
        return []
    if mode != CONSERVATIVE:
        return changed_functions(root, baseline, package,
                                 policy.HERE / 'units.go')
    import critical_conservative
    critical_conservative.resume_unit_deadline(
        package, critical_conservative.unit_budget(config))
    try:
        rows = critical_conservative.changed_functions(
            root, baseline, package, policy.HERE / 'units.go',
            changes, config.get('build_tags'), config)
        current = critical_conservative.RUNS[package][1]
        if current is not None:
            record_legacy_debt(package, current.functions(), rows)
        return rows
    finally:
        critical_conservative.pause_unit_budget(package)
