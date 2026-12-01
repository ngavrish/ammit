#!/usr/bin/env python3
from __future__ import annotations

import argparse
import json
import re
import shutil
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
BASELINE = Path("deploy/py-lint-baseline.json")
TARGETS = ("src", "tools")
MYPY_CODE = re.compile(r"error: .*\[([a-z0-9-]+)\]$")
TIMEOUT_S = 900


def run(argv: list[str]) -> subprocess.CompletedProcess[str]:
    return subprocess.run(argv, capture_output=True, text=True, cwd=ROOT, timeout=TIMEOUT_S, check=False)


def ruff_counts() -> dict[str, int]:
    report = run(["ruff", "check", "--output-format", "json", *TARGETS])
    counts: dict[str, int] = {}
    for violation in json.loads(report.stdout or "[]"):
        code = violation.get("code") or "?"
        counts[code] = counts.get(code, 0) + 1
    return counts


def mypy_counts() -> dict[str, int]:
    report = run(["mypy"])
    counts: dict[str, int] = {}
    for report_line in report.stdout.splitlines():
        code_match = MYPY_CODE.search(report_line)
        if code_match:
            mypy_rule = "mypy-" + code_match.group(1)
            counts[mypy_rule] = counts.get(mypy_rule, 0) + 1
        elif ": error: " in report_line:
            counts["mypy-other"] = counts.get("mypy-other", 0) + 1
    if report.returncode not in (0, 1):
        print(report.stdout, report.stderr)
        counts["mypy-did-not-run"] = 1
    return counts


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--baseline", action="store_true")
    options = parser.parse_args()
    missing = [tool for tool in ("ruff", "mypy") if shutil.which(tool) is None]
    if missing:
        print(f"PY-LINT RED: {', '.join(missing)} not installed (pip install ruff==0.16.6 mypy). A check that does not run is not a pass.")
        return 1
    counts = ruff_counts() | mypy_counts()
    where = ROOT / BASELINE
    if options.baseline:
        where.parent.mkdir(parents=True, exist_ok=True)
        where.write_text(json.dumps(counts, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        print(f"baseline written: {sum(counts.values())} finding(s) across {len(counts)} rule(s) -> {BASELINE}")
        return 0
    try:
        base: dict[str, int] = json.loads(where.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        base = {}
        print(f"  note    no {BASELINE} yet - run with --baseline")
    worse = [f"{rule}: {count}, was {base.get(rule, 0)}" for rule, count in sorted(counts.items()) if count > base.get(rule, 0)]
    paid = [f"{rule}: {counts.get(rule, 0)}, was {was}" for rule, was in sorted(base.items()) if counts.get(rule, 0) < was]
    for rule_line in paid:
        print(f"  paid    {rule_line}")
    for rule_line in worse:
        print(f"  WORSE   {rule_line}")
    if worse:
        print(f"PY-LINT RED: {len(worse)} rule(s) grew. Debt here can be paid and never taken on.")
        return 1
    held = f"nothing grew ({sum(counts.values())} known finding(s) held)"
    shrank = f"nothing grew, {len(paid)} rule(s) shrank - re-run with --baseline to lock the gain in"
    print(f"PY-LINT GREEN: {shrank if paid else held}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
