#!/usr/bin/env python3
"""Vulnerability gate with expiring exceptions.

Reads the output of a scanner, extracts the finding ids, and fails (exit 1) when a
finding has no valid exception or when any exception has expired. There is no
blanket ignore: every exception names one finding id, one tool, a reason, an owner
and an expiry date at most MAX_DAYS in the future.

Standard library only, so it runs on a stock GitHub runner and can be copied
verbatim into other repositories (see docs/supply-chain-security.md).

Usage:
  vuln_gate.py [--exceptions FILE] [--today YYYY-MM-DD] [--max-days N] check
  vuln_gate.py [--exceptions FILE] [--today YYYY-MM-DD] [--max-days N] gate TOOL [INPUT ...]

TOOL selects the parser for INPUT files ("-" or no file reads stdin):
  govulncheck  `govulncheck -format json` output; only findings whose trace reaches
               a called function count (same rule as the text mode exit code).
  npm-audit    `npm audit --json`; only advisories of severity high or critical.
  cargo-audit  `cargo audit --json`; vulnerabilities only (warnings such as unmaintained are not gated).
  ids          one finding id per line; text after the first space is ignored.

Exit codes: 0 pass, 1 findings or expired/invalid exceptions, 2 usage or unreadable input.
"""
import argparse
import datetime
import json
import re
import sys

DEFAULT_EXCEPTIONS = ".github/security-exceptions.yml"
MAX_DAYS = 90
REQUIRED = ("id", "tool", "reason", "owner", "expires")
KNOWN_TOOLS = ("govulncheck", "npm-audit", "cargo-audit", "ids")
ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._:-]*$")


class GateError(Exception):
    pass


def parse_exceptions(text):
    """Parse the strict YAML subset used by the exceptions file.

    Accepted: comments, a top-level `exceptions:` key (or `exceptions: []`), and a list
    of flat mappings written as `- key: value` followed by `  key: value` lines. Values
    are plain or quoted strings. Anything else is an error, so a typo cannot silently
    disable an exception check.
    """
    entries = []
    current = None
    seen_root = False
    for n, raw in enumerate(text.splitlines(), 1):
        line = raw.rstrip()
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if not seen_root:
            if re.fullmatch(r"exceptions:\s*(\[\])?\s*(#.*)?", line):
                seen_root = True
                continue
            raise GateError(f"line {n}: expected 'exceptions:' as the first key")
        m = re.fullmatch(r"(\s*)(- )?([a-z_]+):\s*(.*)", line)
        if not m:
            raise GateError(f"line {n}: cannot parse {raw!r}")
        _, dash, key, value = m.groups()
        value = value.strip()
        if value[:1] in "\"'":
            q = value[0]
            end = value.find(q, 1)
            if end == -1:
                raise GateError(f"line {n}: unterminated quote")
            rest = value[end + 1:].strip()
            if rest and not rest.startswith("#"):
                raise GateError(f"line {n}: text after closing quote")
            value = value[1:end]
        else:
            value = re.sub(r"\s+#.*$", "", value)
        if dash:
            current = {}
            entries.append(current)
        elif current is None:
            raise GateError(f"line {n}: field outside a list entry")
        if key in current:
            raise GateError(f"line {n}: duplicate key {key!r}")
        current[key] = value
    if not seen_root:
        raise GateError("missing 'exceptions:' key")
    return entries


def validate(entries, today, max_days):
    """Return (valid_by_tool, errors). valid_by_tool maps tool -> {id: entry}."""
    errors = []
    valid = {}
    limit = today + datetime.timedelta(days=max_days)
    for i, e in enumerate(entries, 1):
        label = f"exception #{i} ({e.get('id', '?')})"
        missing = [k for k in REQUIRED if not e.get(k)]
        if missing:
            errors.append(f"{label}: missing {', '.join(missing)}")
            continue
        extra = set(e) - set(REQUIRED)
        if extra:
            errors.append(f"{label}: unknown field(s) {', '.join(sorted(extra))}")
            continue
        if not ID_RE.match(e["id"]) or "*" in e["id"]:
            errors.append(f"{label}: id must be one concrete finding id, no wildcards")
            continue
        if e["tool"] not in KNOWN_TOOLS:
            errors.append(f"{label}: unknown tool {e['tool']!r} (known: {', '.join(KNOWN_TOOLS)})")
            continue
        try:
            exp = datetime.date.fromisoformat(e["expires"])
        except ValueError:
            errors.append(f"{label}: expires must be YYYY-MM-DD, got {e['expires']!r}")
            continue
        if exp < today:
            errors.append(f"{label}: EXPIRED on {exp}. Fix the finding or renew with a new reason")
            continue
        if exp > limit:
            errors.append(f"{label}: expires {exp}, more than {max_days} days from {today}")
            continue
        if e["id"] in valid.setdefault(e["tool"], {}):
            errors.append(f"{label}: duplicate exception for {e['tool']}")
            continue
        valid[e["tool"]][e["id"]] = e
    return valid, errors


def ids_govulncheck(data):
    """Yield (id, where) for each called vulnerability in govulncheck JSON output."""
    dec = json.JSONDecoder()
    i = 0
    found = {}
    while True:
        while i < len(data) and data[i].isspace():
            i += 1
        if i >= len(data):
            break
        try:
            obj, i = dec.raw_decode(data, i)
        except json.JSONDecodeError as exc:
            raise GateError(f"input is not govulncheck JSON: {exc}")
        f = obj.get("finding") if isinstance(obj, dict) else None
        if not f:
            continue
        trace = f.get("trace") or []
        if trace and trace[0].get("function"):
            mod = trace[0].get("module", "?")
            ver = trace[0].get("version", "")
            found.setdefault(f["osv"], f"{mod}@{ver}" if ver else mod)
    return sorted(found.items())


def ids_npm_audit(data):
    try:
        obj = json.loads(data)
    except json.JSONDecodeError as exc:
        raise GateError(f"input is not npm audit JSON: {exc}")
    if "error" in obj:
        raise GateError(f"npm audit reported an error: {obj['error'].get('summary', obj['error'])}")
    found = {}
    for name, v in (obj.get("vulnerabilities") or {}).items():
        for via in v.get("via", []):
            if not isinstance(via, dict) or via.get("severity") not in ("high", "critical"):
                continue
            url = via.get("url") or ""
            ident = url.rstrip("/").rsplit("/", 1)[-1] if url else str(via.get("source", ""))
            if ident:
                found.setdefault(ident, f"{via.get('name', name)} ({via['severity']})")
    return sorted(found.items())


def ids_cargo_audit(data):
    try:
        obj = json.loads(data)
    except json.JSONDecodeError as exc:
        raise GateError(f"input is not cargo audit JSON: {exc}")
    found = {}
    for v in ((obj.get("vulnerabilities") or {}).get("list")) or []:
        adv, pkg = v.get("advisory", {}), v.get("package", {})
        if adv.get("id"):
            found.setdefault(adv["id"], f"{pkg.get('name', '?')}@{pkg.get('version', '?')}")
    return sorted(found.items())


def ids_plain(data):
    found = {}
    for line in data.splitlines():
        line = line.strip()
        if line and not line.startswith("#"):
            ident, _, rest = line.partition(" ")
            found.setdefault(ident, rest.strip())
    return sorted(found.items())


PARSERS = {
    "govulncheck": ids_govulncheck,
    "npm-audit": ids_npm_audit,
    "cargo-audit": ids_cargo_audit,
    "ids": ids_plain,
}


def load(args, today):
    try:
        with open(args.exceptions, encoding="utf-8") as fh:
            text = fh.read()
    except FileNotFoundError:
        text = "exceptions: []\n"
    except OSError as exc:
        raise GateError(f"cannot read {args.exceptions}: {exc}")
    return validate(parse_exceptions(text), today, args.max_days)


def read_inputs(paths):
    if not paths:
        paths = ["-"]
    chunks = []
    for p in paths:
        try:
            chunks.append(sys.stdin.read() if p == "-" else open(p, encoding="utf-8").read())
        except OSError as exc:
            raise GateError(f"cannot read {p}: {exc}")
    return chunks


def run(args):
    today = datetime.date.fromisoformat(args.today) if args.today else datetime.date.today()
    valid, errors = load(args, today)
    for msg in errors:
        print(f"::error::{msg}")
    if args.cmd == "check":
        print(f"{sum(len(v) for v in valid.values())} valid exception(s), {len(errors)} problem(s)")
        return 1 if errors else 0

    parser = PARSERS[args.tool]
    findings = {}
    for chunk in read_inputs(args.inputs):
        for ident, where in parser(chunk):
            findings.setdefault(ident, where)
    active = valid.get(args.tool, {})
    blocked = {k: w for k, w in findings.items() if k not in active}
    for ident, where in sorted(blocked.items()):
        print(f"::error::{args.tool}: {ident} {where} has no valid exception")
    for ident in sorted(set(findings) & set(active)):
        e = active[ident]
        print(f"excepted: {ident} {findings[ident]} until {e['expires']} (owner {e['owner']}): {e['reason']}")
    for ident in sorted(set(active) - set(findings)):
        print(f"::warning::exception for {ident} matched nothing; remove it from {args.exceptions}")
    print(f"{args.tool}: {len(findings)} finding(s), {len(blocked)} blocking, {len(errors)} exception problem(s)")
    return 1 if blocked or errors else 0


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--exceptions", default=DEFAULT_EXCEPTIONS)
    ap.add_argument("--today", help="override today's date (tests)")
    ap.add_argument("--max-days", type=int, default=MAX_DAYS)
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("check")
    g = sub.add_parser("gate")
    g.add_argument("tool", choices=sorted(PARSERS))
    g.add_argument("inputs", nargs="*")
    args = ap.parse_args(argv)
    try:
        return run(args)
    except (GateError, ValueError) as exc:
        print(f"::error::{exc}")
        return 2


if __name__ == "__main__":
    sys.exit(main())
