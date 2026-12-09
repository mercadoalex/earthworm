#!/usr/bin/env python3
"""Fail when an npm lockfile contains a package whose license is not on the allowlist.

Usage: check-npm-licenses.py LOCKFILE [ALLOWLIST]
LOCKFILE is a package-lock.json (lockfileVersion 2 or 3). ALLOWLIST defaults to
.github/license-allowlist.txt: one SPDX identifier per line, '#' starts a comment.

An SPDX expression passes when every "AND" term passes and at least one "OR" choice of
each term is allowed. A package with no license field fails ("unlicensed" is unusable
under docs/third-party-code-policy.md). Standard library only.

Old packages sometimes omit the license in the lockfile although their own package.json
declares one. Two ways to resolve them, tried in this order after the lockfile field:
1. `@override node_modules/NAME SPDX` in the allowlist file (the SPDX id is still checked
   against the allowlist; add a comment saying where it was verified). Needs no install.
2. The package.json installed next to the lockfile (run `npm ci --ignore-scripts` first).
Without either, the package fails, unless it is an optional package that is not installed on
this platform.
Exit codes: 0 pass, 1 disallowed or unknown license, 2 usage error.
"""
import json
import os
import re
import sys


def load_allowlist(path):
    allowed = set()
    overrides = {}
    with open(path, encoding="utf-8") as fh:
        for line in fh:
            line = line.split("#", 1)[0].strip()
            if line.startswith("@override"):
                parts = line.split(None, 2)
                if len(parts) != 3:
                    raise ValueError(f"bad override line: {line!r}")
                overrides[parts[1]] = parts[2]
            elif line:
                allowed.add(line)
    return allowed, overrides


def allowed_expr(expr, allowed):
    expr = expr.strip()
    while expr.startswith("(") and expr.endswith(")") and balanced(expr[1:-1]):
        expr = expr[1:-1].strip()
    for op in (" AND ", " OR "):
        parts = split_top(expr, op)
        if len(parts) > 1:
            results = [allowed_expr(p, allowed) for p in parts]
            return all(results) if op == " AND " else any(results)
    return expr in allowed


def balanced(s):
    depth = 0
    for ch in s:
        depth += (ch == "(") - (ch == ")")
        if depth < 0:
            return False
    return depth == 0


def split_top(expr, op):
    parts, depth, start, i = [], 0, 0, 0
    while i < len(expr):
        if expr[i] == "(":
            depth += 1
        elif expr[i] == ")":
            depth -= 1
        elif depth == 0 and expr.startswith(op, i):
            parts.append(expr[start:i])
            i += len(op)
            start = i
            continue
        i += 1
    parts.append(expr[start:])
    return parts


def installed_license(lock, path):
    """License from node_modules/<pkg>/package.json beside the lockfile, or None."""
    manifest = os.path.join(os.path.dirname(os.path.abspath(lock)), path, "package.json")
    try:
        with open(manifest, encoding="utf-8") as fh:
            meta = json.load(fh)
    except (OSError, json.JSONDecodeError):
        return None
    lic = meta.get("license")
    if not lic and isinstance(meta.get("licenses"), list):
        lic = " OR ".join(x.get("type", "") if isinstance(x, dict) else str(x) for x in meta["licenses"])
    return lic


def main(argv):
    if len(argv) not in (2, 3):
        print(__doc__, file=sys.stderr)
        return 2
    lock = argv[1]
    allow = argv[2] if len(argv) == 3 else ".github/license-allowlist.txt"
    try:
        allowed, overrides = load_allowlist(allow)
        with open(lock, encoding="utf-8") as fh:
            packages = json.load(fh).get("packages", {})
    except (OSError, ValueError) as exc:
        print(f"::error::{exc}")
        return 2
    bad = []
    checked = 0
    for path, meta in sorted(packages.items()):
        if not path:  # the root project itself
            continue
        checked += 1
        lic = meta.get("license")
        if isinstance(lic, dict):
            lic = lic.get("type")
        if not lic and path in overrides:
            lic = overrides[path]
        if not lic:
            lic = installed_license(lock, path)
        if not lic and meta.get("optional") and not os.path.isdir(os.path.join(os.path.dirname(os.path.abspath(lock)), path)):
            continue  # optional package for another platform (fsevents on Linux): not installed, not shipped
        if not lic:
            bad.append((path, "<none>"))
        elif not allowed_expr(re.sub(r"\s+", " ", str(lic)), allowed):
            bad.append((path, str(lic)))
    for path, lic in bad:
        print(f"::error::{path}: license {lic} is not on the allowlist {allow}")
    print(f"{lock}: {checked} package(s) checked, {len(bad)} disallowed")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
