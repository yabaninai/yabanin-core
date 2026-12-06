#!/usr/bin/env python3
"""Require exactly the named, unskipped Node TAP test and its summary."""
import re
import sys

NAME = 'rule preview ignores delayed verdicts and errors across edits and drawer scope'


def valid(output: str) -> bool:
    lines = output.splitlines()
    results = [line for line in lines if re.match(r'^(?:not )?ok \d+\b', line)]
    summaries = [line for line in lines if re.match(r'^# (?:tests|pass|fail|skipped)\b', line)]
    plans = [line for line in lines if re.match(r'^1\.\.\d+', line)]
    return (results == [f'ok 1 - {NAME}'] and plans == ['1..1']
            and summaries == ['# tests 1', '# pass 1', '# fail 0', '# skipped 0'])


if __name__ == '__main__':
    if not valid(sys.stdin.read()):
        sys.exit('FAIL browser gate: invalid rule-preview TAP evidence')
