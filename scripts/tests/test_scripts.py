#!/usr/bin/env python3
"""Tests for scripts/vuln_gate.py and scripts/check-npm-licenses.py. Run: python3 scripts/tests/test_scripts.py"""
import contextlib
import importlib.util
import io
import json
import os
import tempfile
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPTS = os.path.dirname(HERE)


def load(name, filename):
    spec = importlib.util.spec_from_file_location(name, os.path.join(SCRIPTS, filename))
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


gate = load("vuln_gate", "vuln_gate.py")
# Repos without an npm lockfile do not ship check-npm-licenses.py; its tests are skipped there.
NPM_SCRIPT = os.path.join(SCRIPTS, "check-npm-licenses.py")
npmlic = load("check_npm_licenses", "check-npm-licenses.py") if os.path.exists(NPM_SCRIPT) else None

TODAY = "2026-12-09"


def run(fn, argv):
    out = io.StringIO()
    with contextlib.redirect_stdout(out), contextlib.redirect_stderr(out):
        rc = fn(argv)
    return rc, out.getvalue()


def govuln_stream(called, uncalled=()):
    msgs = [{"config": {"scanner_name": "govulncheck"}}, {"osv": {"id": "GO-X"}}]
    for osv in called:
        msgs.append({"finding": {"osv": osv, "trace": [{"module": "golang.org/x/net", "version": "v0.17.0", "function": "F"}]}})
    for osv in uncalled:
        msgs.append({"finding": {"osv": osv, "trace": [{"module": "golang.org/x/net", "version": "v0.17.0"}]}})
    return "\n".join(json.dumps(m, indent=1) for m in msgs)


class Base(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)

    def write(self, name, text):
        p = os.path.join(self.tmp.name, name)
        os.makedirs(os.path.dirname(p), exist_ok=True)
        with open(p, "w", encoding="utf-8") as fh:
            fh.write(text)
        return p

    def gate(self, exceptions, tool, data, extra=()):
        exc = self.write("exc.yml", exceptions)
        inp = self.write("in.json", data)
        return run(gate.main, ["--exceptions", exc, "--today", TODAY, *extra, "gate", tool, inp])


GOOD = """exceptions:
  - id: GO-2026-0001
    tool: govulncheck
    reason: "needs go 1.26, tracked in #12"  # comment
    owner: "@mercadoalex"
    expires: 2027-01-15
"""


class VulnGate(Base):
    def test_high_finding_without_exception_fails(self):
        rc, out = self.gate("exceptions: []\n", "govulncheck", govuln_stream(["GO-2026-0001"]))
        self.assertEqual(rc, 1)
        self.assertIn("GO-2026-0001", out)

    def test_clean_scan_passes(self):
        rc, _ = self.gate("exceptions: []\n", "govulncheck", govuln_stream([]))
        self.assertEqual(rc, 0)

    def test_uncalled_finding_does_not_block(self):
        rc, _ = self.gate("exceptions: []\n", "govulncheck", govuln_stream([], ["GO-2026-0002"]))
        self.assertEqual(rc, 0)

    def test_valid_exception_passes(self):
        rc, out = self.gate(GOOD, "govulncheck", govuln_stream(["GO-2026-0001"]))
        self.assertEqual(rc, 0, out)
        self.assertIn("excepted: GO-2026-0001", out)

    def test_exception_does_not_cover_other_id(self):
        rc, _ = self.gate(GOOD, "govulncheck", govuln_stream(["GO-2026-0001", "GO-2026-0009"]))
        self.assertEqual(rc, 1)

    def test_exception_is_per_tool(self):
        rc, _ = self.gate(GOOD, "ids", "GO-2026-0001\n")
        self.assertEqual(rc, 1)

    def test_expired_exception_fails_even_when_scan_is_clean(self):
        rc, out = self.gate(GOOD.replace("2027-01-15", "2026-12-08"), "govulncheck", govuln_stream([]))
        self.assertEqual(rc, 1)
        self.assertIn("EXPIRED", out)

    def test_expired_exception_does_not_cover_the_finding(self):
        rc, _ = self.gate(GOOD.replace("2027-01-15", "2026-12-01"), "govulncheck", govuln_stream(["GO-2026-0001"]))
        self.assertEqual(rc, 1)

    def test_expiry_too_far_away_fails(self):
        rc, out = self.gate(GOOD.replace("2027-01-15", "2030-01-01"), "govulncheck", govuln_stream([]))
        self.assertEqual(rc, 1)
        self.assertIn("more than 90 days", out)

    def test_wildcard_and_missing_fields_fail(self):
        rc, _ = self.gate(GOOD.replace("GO-2026-0001", "GO-2026-*"), "govulncheck", govuln_stream([]))
        self.assertEqual(rc, 1)
        rc, _ = self.gate(GOOD.replace("    owner:", "    own:"), "govulncheck", govuln_stream([]))
        self.assertEqual(rc, 1)

    def test_malformed_file_is_a_usage_error(self):
        rc, _ = self.gate("- id: x\n", "govulncheck", govuln_stream([]))
        self.assertEqual(rc, 2)

    def test_check_subcommand(self):
        exc = self.write("e.yml", GOOD)
        rc, _ = run(gate.main, ["--exceptions", exc, "--today", TODAY, "check"])
        self.assertEqual(rc, 0)
        rc, _ = run(gate.main, ["--exceptions", exc, "--today", "2027-02-01", "check"])
        self.assertEqual(rc, 1)

    def test_missing_exceptions_file_means_no_exceptions(self):
        inp = self.write("in.json", govuln_stream(["GO-2026-0001"]))
        rc, _ = run(gate.main, ["--exceptions", os.path.join(self.tmp.name, "none.yml"), "--today", TODAY, "gate", "govulncheck", inp])
        self.assertEqual(rc, 1)

    def test_npm_audit_high_blocks_moderate_does_not(self):
        audit = {"vulnerabilities": {
            "foo": {"via": [{"source": 1, "name": "foo", "severity": "high", "url": "https://github.com/advisories/GHSA-aaaa-bbbb-cccc"}]},
            "bar": {"via": [{"source": 2, "name": "bar", "severity": "moderate", "url": "https://github.com/advisories/GHSA-dddd-eeee-ffff"}, "foo"]},
        }}
        rc, out = self.gate("exceptions: []\n", "npm-audit", json.dumps(audit))
        self.assertEqual(rc, 1)
        self.assertIn("GHSA-aaaa-bbbb-cccc", out)
        self.assertNotIn("GHSA-dddd", out)
        exc = GOOD.replace("GO-2026-0001", "GHSA-aaaa-bbbb-cccc").replace("govulncheck", "npm-audit")
        rc, _ = self.gate(exc, "npm-audit", json.dumps(audit))
        self.assertEqual(rc, 0)

    def test_cargo_audit(self):
        audit = {"vulnerabilities": {"list": [{"advisory": {"id": "RUSTSEC-2099-0001"}, "package": {"name": "x", "version": "1.0.0"}}]}}
        rc, out = self.gate("exceptions: []\n", "cargo-audit", json.dumps(audit))
        self.assertEqual(rc, 1)
        self.assertIn("RUSTSEC-2099-0001", out)


@unittest.skipIf(npmlic is None, "no check-npm-licenses.py in this repo")
class NpmLicenses(Base):
    def lock(self, **licenses):
        pk = {"": {"name": "root"}}
        for name, lic in licenses.items():
            pk["node_modules/" + name] = {"license": lic} if lic else {}
        return self.write("package-lock.json", json.dumps({"lockfileVersion": 3, "packages": pk}))

    def check(self, **licenses):
        allow = self.write("allow.txt", "# c\nMIT\nApache-2.0  # x\nBSD-3-Clause\n")
        return run(npmlic.main, ["x", self.lock(**licenses), allow])

    def test_allowed(self):
        self.assertEqual(self.check(a="MIT", b="(MIT OR GPL-3.0)", c="MIT AND Apache-2.0")[0], 0)

    def test_gpl_fails(self):
        rc, out = self.check(a="MIT", b="GPL-3.0-only")
        self.assertEqual(rc, 1)
        self.assertIn("node_modules/b", out)

    def test_and_requires_all(self):
        self.assertEqual(self.check(a="(MIT AND GPL-3.0)")[0], 1)

    def test_missing_license_fails(self):
        self.assertEqual(self.check(a=None)[0], 1)

    def test_license_read_from_installed_package_when_lock_has_none(self):
        allow = self.write("allow.txt", "MIT\n")
        lock = self.lock(a=None, b=None)
        base = os.path.dirname(lock)
        for name, lic in (("a", "MIT"), ("b", "GPL-3.0-only")):
            self.write(f"node_modules/{name}/package.json", json.dumps({"name": name, "license": lic}))
        rc, out = run(npmlic.main, ["x", lock, allow])
        self.assertEqual(rc, 1)
        self.assertIn("node_modules/b: license GPL-3.0-only", out)
        self.assertNotIn("node_modules/a:", out)
        self.assertTrue(os.path.isdir(os.path.join(base, "node_modules", "a")))

    def test_override_fills_a_missing_license_but_is_still_checked(self):
        lock = self.lock(a=None, b=None)
        ok = self.write("ok.txt", "MIT\n@override node_modules/a MIT\n@override node_modules/b MIT\n")
        self.assertEqual(run(npmlic.main, ["x", lock, ok])[0], 0)
        bad = self.write("bad.txt", "MIT\n@override node_modules/a MIT\n@override node_modules/b GPL-3.0-only\n")
        rc, out = run(npmlic.main, ["x", lock, bad])
        self.assertEqual(rc, 1)
        self.assertIn("node_modules/b", out)


if __name__ == "__main__":
    unittest.main()
