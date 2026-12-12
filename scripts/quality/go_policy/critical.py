#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Bounded real fuzz and mutation gates for critical Go functions."""
import argparse
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import time

import mutation_audit
import critical_conservative as conservative
import critical_results as results
import critical_scope as scope
import source

HERE = Path(__file__).resolve().parent


def remaining(deadline):
    value = deadline - time.monotonic()
    if value < 1:
        raise TimeoutError('Per-package check budget exhausted; incomplete is not passed')
    return value


def checked(argv, root, log, deadline, env=None):
    code = source.execute(argv, root, log, remaining(deadline), env_updates=env)
    if code:
        raise ValueError(f'Critical check exited {code}: {log}')


def go_args(tags):
    return ['go', 'test', '-count=1', '-parallel=1', *(['-tags=' + tags] if tags else [])]


def fuzz_targets(root, package, tags, out, deadline):
    listing = out / 'fuzz-list.log'
    checked(go_args(tags) + ['-list=^Fuzz', './' + package], root, listing, deadline)
    return re.findall(r'^Fuzz\w+$', listing.read_text(), flags=re.M)


def test_targets(root, package, tags, out, deadline):
    listing = out / 'test-list.log'
    checked(go_args(tags) + ['-list=^Test', './' + package], root, listing, deadline)
    return re.findall(r'^Test\w+$', listing.read_text(), flags=re.M)


def unit_suite(root, package, tags, out, deadline):
    log = out / 'unit-suite.log'
    checked(go_args(tags) + ['./' + package], root, log, deadline)
    return {'status': 'passed', 'evidence': log.name}


def seed_functions(functions):
    """Functions whose fuzz-seed block coverage this package must prove.

    Conservative selection marks every selected function as seed-demanding:
    literally-changed bodies, consumers bound to changed declarations or
    rewritten tests, and — because an unresolved mapping must not drop the
    historical demand — every production function of a widened package.
    Legacy rows carry no marker and keep the historical demand on every
    selected function.
    """
    marked = [fn for fn in functions if 'seed' in fn]
    return [fn for fn in marked if fn['seed']] if marked else list(functions)


def seed_debt_report(profile, functions, tags):
    """Report uncovered untouched baseline functions without changing verdict."""
    if not functions:
        return {'build_tags': tags, 'state': 'not_compiled_no_relevant_legacy_debt',
                'status': 'not_applicable', 'failing_functions': [],
                'unassessed_functions': [], 'applicable': False,
                'usable_profile': False}
    failures = results.seed_coverage_report(profile, functions)
    unassessed = [fn for fn in failures if fn.get('profile_rows') == 0]
    state = 'applicable_missing_profile_or_rows' if unassessed else 'assessed'
    return {'build_tags': tags, 'state': state,
            'status': 'unassessed_legacy_debt' if unassessed else 'non_blocking_legacy_debt',
            'failing_functions': failures,
            'unassessed_functions': [fn['function'] for fn in unassessed],
            'applicable': bool(functions),
            'usable_profile': bool(functions) and not unassessed}


def unassessed_debt_profile(profile):
    return (profile.get('state') == 'applicable_missing_profile_or_rows'
            or not profile['usable_profile'])


def seed_debt_status(profiles):
    """Only complete usable fuzz evidence can establish a clean debt result."""
    applicable = [profile for profile in profiles if profile.get('applicable', True)]
    if not applicable:
        return not_applicable_debt_status(profiles)
    if any(unassessed_debt_profile(profile) for profile in applicable):
        return 'unassessed_legacy_debt'
    if any(profile['failing_functions'] for profile in applicable):
        return 'non_blocking_legacy_debt'
    if any(profile.get('state') == 'no_fuzz_targets' for profile in profiles):
        return 'mixed_assessed_and_no_fuzz_targets'
    return 'no_uncovered_legacy_debt'


def not_applicable_debt_status(profiles):
    if not profiles:
        return 'unassessed_legacy_debt'
    if not any(profile.get('state') for profile in profiles):
        return 'not_applicable_no_fuzz_profile'
    if all(profile.get('state') == 'not_compiled_no_relevant_legacy_debt'
           for profile in profiles):
        return 'not_applicable_no_legacy_debt'
    return 'not_applicable_no_fuzz_targets'


def fuzz(root, package, functions, tags, out, deadline, override=None,
         max_fuzz_seconds=None, *, names=None):
    if names is None:
        names = fuzz_targets(root, package, tags, out, deadline)
    if not names:
        raise ValueError('No fuzz target in critical package: ' + package)
    profile = out / 'fuzz-seeds.cover'
    checked(go_args(tags) + ['-run=^(' + '|'.join(names) + ')$', '-coverprofile=' + str(profile),
                            './' + package], root, out / 'fuzz-seeds.log', deadline)
    verify_seed_replay(profile, seed_functions(functions), package, out, override)
    executions = {}
    for index, name in enumerate(names):
        seconds = max(1, int((remaining(deadline) - 10) / (len(names) - index)))
        if max_fuzz_seconds is not None:
            seconds = min(seconds, max_fuzz_seconds)
        log = out / (name + '.log')
        checked(go_args(tags) + ['-run=^$', '-fuzz=^' + name + '$', f'-fuzztime={seconds}s',
                                './' + package], root, log, deadline)
        try:
            executions[name] = results.fuzz_executions(log)
            continue
        except ValueError:
            # Only a corpus-heavy run that spent its whole window gathering
            # seed baseline coverage earns one bounded retry. Every other
            # zero-execution shape is a real red and is re-raised untouched.
            if not results.baseline_only_fuzz_log(log):
                raise
        # Preserve the baseline-only attempt under its own name and retry in
        # a fresh log: primary evidence is never overwritten. The retry
        # window is evidence-based: the projected seed-corpus baseline cost
        # taken from the attempt's own progress evidence, sized 1.25x + 2s
        # so the corpus finishes with headroom to generate executions, and
        # clamped by the remaining mode deadline. Later targets recompute
        # their fair share from the remaining time, so the total budget
        # never extends.
        baseline_log = out / (name + '-baseline-only.log')
        log.rename(baseline_log)
        window = results.baseline_retry_window(baseline_log)
        if window is None:
            raise ValueError('Baseline-only fuzz attempt lacks usable '
                             'progress evidence: ' + str(baseline_log))
        retry_seconds = max(1, int(min(remaining(deadline) - 10, window)))
        retry_log = out / (name + '-retry.log')
        checked(go_args(tags) + ['-run=^$', '-fuzz=^' + name + '$',
                                 f'-fuzztime={retry_seconds}s', './' + package],
                root, retry_log, deadline)
        executions[name] = results.fuzz_executions(retry_log)
    return executions


def verify_seed_replay(profile, demand, package, out, override):
    failures = results.seed_coverage_report(profile, demand)
    if not failures:
        return
    failure = results.seed_coverage_error(failures[0])
    if override is None:
        evidence = out / 'fuzz-seed-gaps.json'
        source.write(evidence, {'package': package, 'seed_selected': len(demand),
                                'failing_functions': len(failures), 'functions': failures})
        raise ValueError(f'{failure}; {len(failures)}/{len(demand)} functions '
                         f'failed seed coverage; evidence: {evidence}')
    record = preview2_seed_override_record(override, package, failures, len(demand), failure)
    source.write(out / 'fuzz-seed-override.json', record)
    print('Critical Go seed-block override (Preview2, base ' + override['base'] + '): '
          + package + ': ' + str(record['failing_functions']) + '/'
          + str(record['seed_selected']) + ' seed-selected functions with '
          + str(record['uncovered_blocks']) + ' uncovered blocks deferred to Preview3')


def mutation(root, package, functions, tags, out, deadline, gremlins):
    report = out / 'mutations.json'
    argv = [gremlins, 'unleash', str(root / package), '--workers=1',
            '--tags=' + tags, '--output=' + str(report), '--invert-logical',
            '--invert-bitwise', '--invert-assignments', '--remove-self-assignments']
    with mutation_audit.environment(out) as env:
        checked(argv, root / package, out / 'mutation.log', deadline, env)
    mutation_audit.validate(out / 'go-audit', report)
    return results.mutation_report(report, functions, package)


BUDGET_KINDS = ('unit', 'fuzz', 'mutation')
APPROVED_BUDGET = {'unit': 420, 'fuzz': 420, 'mutation': 300}
# Fuzz discovery draws this budget even when requested by the unit phase.
FUZZ_REMAINDERS = {}


def budget(config):
    """Approved per-package seconds by check kind; any deviation is an error.

    The versioned budget block replaced the flat seconds_per_package_and_kind
    field so fuzzing can carry a different approved ceiling than unit and
    mutation. Kind budgets are shared across the package's build modes.
    """
    block = config.get('budget')
    if not isinstance(block, dict) or block.get('schema_version') != 1:
        raise ValueError('Expected budget schema 1 with seconds_per_package by kind')
    seconds = block.get('seconds_per_package')
    if not isinstance(seconds, dict) or set(seconds) != set(BUDGET_KINDS):
        raise ValueError('Budget must define exactly unit, fuzz and mutation seconds')
    if seconds != APPROVED_BUDGET:
        raise ValueError('Expected approved budgets unit=420s fuzz=420s mutation=300s')
    return seconds


SEED_OVERRIDE_ENV = 'CRITICAL_SEED_BLOCK_OVERRIDE_BASE'


def seed_override_binding(base):
    """Preview2-only, base-bound binding for the seed-block acceptance stopgap.

    Activates solely when the environment names this run's exact task base,
    and solely relaxes the fuzz seed-replay block check. Any other value
    fails closed before checks start. Preview3 must replace this handling
    with a real acceptance redesign and remove the override entirely.
    """
    wanted = os.environ.get(SEED_OVERRIDE_ENV)
    # An empty value means absent: CI renders conditional expressions to ''
    # when the guard does not hold, and that must keep the strict gate.
    if not wanted:
        return None
    if wanted != base:
        raise ValueError('Preview2 seed-block override base mismatch: '
                         + SEED_OVERRIDE_ENV + '=' + wanted + ' vs base ' + base)
    return {'base': base, 'activations': []}


def preview2_seed_override_record(override, package, failing, selected, failure):
    """Machine-readable evidence for one relaxed seed-block check."""
    record = {'override': 'preview2-seed-block', 'base': override['base'],
              'package': package, 'default_verdict': failure,
              'seed_selected': selected, 'failing_functions': len(failing),
              'uncovered_blocks': sum(fn['uncovered_blocks'] for fn in failing),
              'functions': failing,
              'deferred': 'Preview3 acceptance redesign; this handling is temporary'}
    override['activations'].append({'package': package,
                                    'failing_functions': record['failing_functions'],
                                    'uncovered_blocks': record['uncovered_blocks'],
                                    'evidence': 'fuzz-seed-override.json'})
    return record


def apply_seed_override_status(report, override):
    """Never let an overridden run look like a clean pass."""
    if not (override and override['activations']):
        return
    report['seed_block_override'] = {
        'mode': 'preview2-temporary', 'base': override['base'],
        'packages': override['activations'],
        'note': 'fuzz seed-replay block acceptance only; every other check enforced; '
                'Preview3 must land the acceptance redesign and delete this override'}
    report['status'] = 'passed-seed-block-override'


def validate_config(config):
    if config.get('schema_version') != 2:
        raise ValueError('Expected critical config schema 2')
    if 'seconds_per_package_and_kind' in config:
        raise ValueError('Legacy seconds_per_package_and_kind was replaced by the '
                         'versioned budget block')
    budget(config)
    if not config.get('critical_paths') or not config.get('build_tags'):
        raise ValueError('Critical scope and build modes must not be empty')
    if config.get('fuzz_applicability') != 'fuzz-targets':
        raise ValueError("Expected fuzz applicability 'fuzz-targets' (per-mode target detection)")
    validate_mutation_scope(config)


def validate_mutation_scope(config):
    """Mutation qualification is an explicit list of critical packages."""
    qualified = config.get('mutation_qualified_packages')
    if not isinstance(qualified, list):
        raise ValueError('mutation_qualified_packages must be an explicit versioned list')
    unknown = [name for name in qualified
               if not isinstance(name, str) or not scope.is_critical(name + '/x.go', config['critical_paths'])]
    if unknown:
        raise ValueError('Mutation-qualified packages must be critical package paths: ' + str(unknown))


def check_version(gremlins, config):
    text = subprocess.check_output([gremlins, '--version'], text=True)
    if not re.search(r'(?<![\d.])v?' + re.escape(config['gremlins_version']) + r'(?![\d.])', text):
        raise ValueError('Unexpected Gremlins version: ' + text.strip())
    return text.strip()


def active_files(root, package, tags, out, deadline):
    listing = out / 'package.json'
    checked(['go', 'list', '-e', '-json', *(['-tags=' + tags] if tags else []), './' + package],
            root, listing, deadline)
    data = json.loads(listing.read_text())
    files = data.get('GoFiles', []) + data.get('CgoFiles', [])
    error = data.get('Error', {}).get('Err')
    if error and (files or not error.startswith('build constraints exclude all Go files in ')):
        raise ValueError(f'Cannot list critical package {package} in build mode {tags!r}: {error}')
    if data.get('DepsErrors'):
        raise ValueError(f"Cannot list critical package {package}: {data['DepsErrors'][0]['Err']}")
    return {str(Path(package) / name) for name in files}


def active_functions(root, package, functions, tags, out, deadline):
    files = active_files(root, package, tags, out, deadline)
    return [fn for fn in functions if fn['file'] in files]


def run_package(root, package, functions, config, out, gremlins, override=None):
    FUZZ_REMAINDERS.pop(package, None)
    debt = scope.LEGACY_DEBT.get(package, [])
    debt_report = []
    qualified = package in set(config['mutation_qualified_packages'])
    seconds = budget(config)
    result = {}
    for kind in ('unit', 'fuzz', 'mutation'):
        kind_results, kind_debt = run_package_kind(
            root, package, functions, config, out, gremlins, qualified,
            seconds[kind], kind, override, debt)
        result.update(kind_results)
        debt_report.extend(kind_debt)
    if debt:
        status = seed_debt_status(debt_report)
        failures = [profile for profile in debt_report
                    if profile['state'] == 'assessed' and profile['failing_functions']]
        unassessed = [profile['build_tags'] for profile in debt_report
                      if profile['state'] == 'applicable_missing_profile_or_rows']
        result['seed_debt'] = {'status': status, 'functions': debt,
                               'failures': failures, 'modes': debt_report,
                               'unassessed_modes': unassessed}
    return result


def run_package_kind(root, package, functions, config, out, gremlins,
                     qualified, seconds, kind, override, debt):
    """Run one gate kind across build modes and collect legacy seed evidence."""
    deadline = time.monotonic() + seconds
    if kind == 'fuzz':
        deadline = resume_fuzz_deadline(package, seconds)
    output, debt_profiles, covered = {}, [], set()
    for index, tags in enumerate(config['build_tags']):
        target = out / kind / str(index)
        target.mkdir(parents=True)
        if kind == 'unit':
            # Discovery may have paused and rebased the package deadline.
            deadline = conservative.resume_unit_deadline(package, seconds)
        mode_deadline = time.monotonic() + remaining(deadline) / (
            len(config['build_tags']) - index)
        selected = active_functions(root, package, functions, tags, target,
                                    mode_deadline)
        covered.update(fn['file'] for fn in selected)
        output[kind + ':' + tags] = run_selected_mode(
            kind, root, package, selected, tags, target, mode_deadline,
            gremlins, qualified, override)
        mode_debt = mode_debt_evidence(kind, target, debt, tags, package,
                                       mode_deadline, root)
        if mode_debt:
            debt_profiles.append(mode_debt)
    if {fn['file'] for fn in functions} - covered:
        raise ValueError('Changed critical files are absent from all configured build modes')
    return output, debt_profiles


def run_selected_mode(kind, root, package, selected, tags, target, deadline,
                      gremlins, qualified, override):
    """Keep legacy call shape for strict mode and thread explicit overrides."""
    args = (kind, root, package, selected, tags, target, deadline, gremlins,
            qualified)
    return run_mode(*args) if override is None else run_mode(*args, override)


def report_mode_debt(target, profile, debt, tags, package):
    """Report only legacy functions compiled in this fuzz build mode."""
    data = json.loads((target / 'package.json').read_text())
    names = data.get('GoFiles', []) + data.get('CgoFiles', [])
    active = {str(Path(package) / name) for name in names}
    return seed_debt_report(profile, [fn for fn in debt if fn['file'] in active], tags)


def mode_debt_evidence(kind, target, debt, tags, package, deadline, root):
    """Bind debt evidence to a usable per-mode seed profile or its absence."""
    if kind != 'fuzz' or not debt:
        return None
    profile = target / 'fuzz-seeds.cover'
    relevant = report_mode_debt(target, profile, debt, tags, package) if profile.exists() else None
    if not relevant:
        relevant = missing_mode_debt_evidence(target, debt, tags, package,
                                              deadline, root, profile)
    data = json.loads((target / 'package.json').read_text())
    active = {str(Path(package) / name)
              for name in data.get('GoFiles', []) + data.get('CgoFiles', [])}
    relevant['compiled_functions'] = [fn for fn in debt if fn['file'] in active]
    relevant['excluded_functions'] = [fn for fn in debt if fn['file'] not in active]
    return relevant


def missing_mode_debt_evidence(target, debt, tags, package, deadline,
                               root, profile):
    data = json.loads((target / 'package.json').read_text())
    names = data.get('GoFiles', []) + data.get('CgoFiles', [])
    active = {str(Path(package) / name) for name in names}
    active_debt = [fn for fn in debt if fn['file'] in active]
    if not active_debt:
        return seed_debt_report(profile, [], tags)
    if not fuzz_targets(root, package, tags, target, deadline):
        return {'build_tags': tags, 'state': 'no_fuzz_targets',
                'status': 'not_applicable', 'usable_profile': False,
                'applicable': False, 'failing_functions': [],
                'unassessed_functions': []}
    return {'build_tags': tags, 'state': 'applicable_missing_profile_or_rows',
            'status': 'unassessed_legacy_debt', 'usable_profile': False,
            'applicable': bool(active_debt), 'failing_functions': [],
            'unassessed_functions': [fn['name'] for fn in active_debt]}


def unit_mode(root, package, tags, out, deadline):
    # Where fuzz infrastructure is absent, the package's unit suite must pass.
    names, deadline = discover_fuzz_for_unit(root, package, tags, out, deadline)
    if names:
        return {'status': 'not_applicable',
                'reason': 'skipped: fuzz-target package, fuzz kind owns execution (N/A)'}
    if not test_targets(root, package, tags, out, deadline):
        return {'status': 'not_applicable', 'reason': 'skipped: no unit tests in package (N/A)'}
    return unit_suite(root, package, tags, out, deadline)


def discover_fuzz_for_unit(root, package, tags, out, deadline):
    """Charge the fuzz listing to the fuzz budget, preserving this unit slice."""
    unit_seconds = APPROVED_BUDGET['unit']
    package_deadline = conservative.resume_unit_deadline(package, unit_seconds)
    conservative.pause_unit_budget(package)
    discovery = resume_fuzz_deadline(package, APPROVED_BUDGET['fuzz'])
    try:
        names = fuzz_targets(root, package, tags, out, discovery)
    finally:
        FUZZ_REMAINDERS[package] = max(0.0, discovery - time.monotonic())
        resumed = conservative.resume_unit_deadline(package, unit_seconds)
    return names, resumed - (package_deadline - deadline)


def resume_fuzz_deadline(package, seconds):
    return time.monotonic() + FUZZ_REMAINDERS.pop(package, seconds)


def run_mode(kind, root, package, functions, tags, out, deadline, gremlins, qualified,
             override=None):
    if not functions:
        return {'status': 'not_applicable', 'reason': 'no selected function in this build mode'}
    if kind == 'unit':
        return unit_mode(root, package, tags, out, deadline)
    if kind == 'fuzz':
        names = fuzz_targets(root, package, tags, out, deadline)
        if not names:
            return {'status': 'not_applicable', 'reason': 'skipped: no fuzz targets (N/A)'}
        return fuzz(root, package, functions, tags, out, deadline, override, names=names)
    if not qualified:
        return {'status': 'not_applicable',
                'reason': 'skipped: no gremlins-qualified unit mode (N/A)'}
    return mutation(root, package, functions, tags, out, deadline, gremlins)


def applicability_lines(report):
    lines = []
    for package, entry in report['packages'].items():
        for key, value in sorted(entry.get('checks', {}).items()):
            if isinstance(value, dict) and value.get('status') == 'not_applicable':
                lines.append(f'{package} [{key}]: ' + value.get('reason', 'not applicable'))
    return lines


def resolve_run_scope(args, root):
    if getattr(args, 'full', False):
        if os.environ.get(SEED_OVERRIDE_ENV):
            raise ValueError('Full critical audit does not allow the Preview2 seed-block override')
        return None, None
    if not args.base or not args.base.strip():
        raise ValueError('Critical Go requires a nonempty --base or explicit --full')
    base = source.git(root, 'rev-parse', '--verify', '--end-of-options',
                      args.base + '^{commit}').decode().strip()
    return base, seed_override_binding(base)


def full_package_rows(root, package, paths, config, out):
    seconds = budget(config)['unit']
    deadline = conservative.resume_unit_deadline(package, seconds)
    compiled = set()
    for index, tags in enumerate(config['build_tags']):
        target = out / str(index)
        target.mkdir(parents=True)
        compiled.update(active_files(root, package, tags, target, deadline))
    rows = conservative.unit_rows(root, compiled.intersection(paths), HERE / 'units.go',
                                  package=package, config=config)
    conservative.pause_unit_budget(package)
    return scope.function_rows({row['path']: row['units'] for row in rows})


def full_targets(root, config, out):
    scope.LEGACY_DEBT.clear()
    conservative.reset_selection()
    targets = {}
    for index, package in enumerate(conservative.critical_packages(root, config['critical_paths'])):
        paths = scope.package_files(root, package)
        if not paths:
            continue
        functions = full_package_rows(root, package, paths, config, out / str(index))
        if functions:
            targets[package] = functions
    return targets


def select_audit_targets(root, base, config, out, report):
    if base is None:
        return full_targets(root, config, out / 'full-selection')
    mode = scope.selector_mode()
    targets = scope.targets(root, base, config)
    if mode == scope.CONSERVATIVE:
        report['selector'] = {
            'mode': mode,
            'evidence': scope.selection_evidence(),
            'seed_demand_scope': (
                'seed flags are fuzz-seed demands, enforced only in build modes '
                'where the package has fuzz targets; a selected critical function '
                'in a fuzz-less package relies on the unit-suite gate'),
        }
    for package, debt in scope.LEGACY_DEBT.items():
        if debt:
            status = 'pending' if package in targets else 'not_applicable'
            report['packages'][package] = {'functions': targets.get(package, []), 'status': status,
                                           'checks': {'seed_debt': {
                                               'status': seed_debt_status([]), 'functions': debt,
                                               'failures': [], 'unassessed_modes': config['build_tags']}}}
    return targets


def run_checks(root, targets, config, out, gremlins, report, override):
    if not targets:
        report['status'] = 'not_applicable'
        return
    for package, functions in targets.items():
        report['packages'].setdefault(package, {'functions': functions, 'status': 'pending'})
    source.write(out / 'report.json', report)
    report['environment'] = source.environment(root, gremlins)
    report['gremlins'] = check_version(gremlins, config)
    execute_targets(root, targets, config, out, gremlins, report, override)
    if source.environment(root, gremlins) != report['environment']:
        raise ValueError('Tool environment changed during critical checks')
    report['status'] = 'passed'
    apply_seed_override_status(report, override)


def print_report_notes(report):
    for line in applicability_lines(report):
        print('Critical Go applicability: ' + line)
    if report.get('selector'):
        print('Critical selector: ' + report['selector']['mode'])
    if report.get('seed_block_override'):
        print('Critical Go seed-block override active: temporary Preview2 handling; '
              'Preview3 must land the acceptance redesign and remove this override')


def run(args):
    root, out = args.root.resolve(), args.output.resolve()
    config = json.loads((HERE / 'critical.json').read_text())
    validate_config(config)
    base, override = resolve_run_scope(args, root)
    if out.exists():
        raise ValueError('Use a fresh output directory; evidence must not be overwritten')
    out.mkdir(parents=True)
    before = source.snapshot(root)
    report = {'base': base, 'scope': 'full' if base is None else 'changed', 'source': before,
              'config_sha256': source.digest(HERE / 'critical.json'), 'packages': {}, 'status': 'running'}
    source.write(out / 'report.json', report)
    try:
        targets = select_audit_targets(root, base, config, out, report)
        run_checks(root, targets, config, out, args.gremlins, report, override)
        if source.snapshot(root) != before:
            raise ValueError('Source changed while critical checks ran')
    except (ValueError, OSError, subprocess.SubprocessError) as exc:
        report.update(status='failed', error=str(exc))
        raise
    finally:
        source.write(out / 'report.json', report)
        print_report_notes(report)
    print('Critical Go checks: ' + report['status'] + '; ' + str(out / 'report.json'))
    print('Report SHA256: ' + source.digest(out / 'report.json'))
    return 0


def execute_targets(root, targets, config, out, gremlins, report, override=None):
    with tempfile.TemporaryDirectory(prefix='yabanin-critical-') as tmp:
        isolated = Path(tmp)
        source.copy_source(root, isolated)
        for index, (package, functions) in enumerate(targets.items()):
            target = out / str(index)
            entry = report['packages'].setdefault(package, {'functions': functions})
            entry['status'] = 'running'
            source.write(out / 'report.json', report)
            try:
                if override is None:
                    value = run_package(isolated, package, functions, config, target,
                                        gremlins)
                else:
                    value = run_package(isolated, package, functions, config, target,
                                        gremlins, override)
                report['packages'][package] = {'functions': functions, 'checks': value}
                source.write(out / 'report.json', report)
            except (ValueError, OSError, subprocess.SubprocessError):
                entry['status'] = 'failed'
                raise
            finally:
                corpus = isolated / package / 'testdata/fuzz'
                if corpus.exists():
                    shutil.copytree(corpus, target / 'fuzz-corpus', dirs_exist_ok=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--root', type=Path, default=HERE.parents[2])
    audit = parser.add_mutually_exclusive_group(required=True)
    audit.add_argument('--base', help='Compare against this Git commit')
    audit.add_argument('--full', action='store_true', help='Audit all functions in configured build modes')
    parser.add_argument('--gremlins', required=True)
    parser.add_argument('--output', type=Path, required=True)
    try:
        return run(parser.parse_args())
    except (ValueError, OSError, subprocess.SubprocessError) as exc:
        print('Critical Go gate error: ' + str(exc), file=sys.stderr)
        return 2


if __name__ == '__main__':
    sys.exit(main())
