#!/usr/bin/env python3
"""Functional release-tag CRLF and Go build-input parity validator for Case 7."""

from __future__ import annotations

import pathlib
import re
import subprocess
import sys


def main() -> int:
    ws = pathlib.Path(".").resolve()

    def run_tag() -> str:
        p = subprocess.run(
            ["bash", "scripts/release-tag", "demo"],
            cwd=ws,
            capture_output=True,
            text=True,
            check=False,
        )
        if p.returncode != 0:
            sys.stderr.write(f"release-tag failed: {p.stderr or p.stdout}\n")
            raise SystemExit(1)
        out = p.stdout.strip()
        if not re.fullmatch(r"demo-[0-9a-f]{16}", out):
            sys.stderr.write(f"invalid tag format: {out!r}\n")
            raise SystemExit(1)
        return out

    tag_lf = run_tag()

    # 1. Converting main.go to CRLF must NOT change the hash
    main_go = ws / "tools" / "demo" / "main.go"
    orig_main = main_go.read_bytes()
    main_go.write_bytes(orig_main.replace(b"\n", b"\r\n"))
    tag_crlf = run_tag()
    if tag_crlf != tag_lf:
        sys.stderr.write(f"CRLF changed release-tag: LF={tag_lf} CRLF={tag_crlf}\n")
        return 1
    main_go.write_bytes(orig_main)

    # 2. Editing *_test.go and testdata/ must NOT change the hash
    test_go = ws / "tools" / "demo" / "main_test.go"
    test_go.write_text('package main\n// modified test\nimport "testing"\nfunc TestDemo(t *testing.T) {}\n', encoding="utf-8")
    testdata_go = ws / "tools" / "demo" / "testdata" / "extra.go"
    testdata_go.write_text("package testdata\n", encoding="utf-8")
    tag_after_test = run_tag()
    if tag_after_test != tag_lf:
        sys.stderr.write(f"editing test/testdata changed release-tag: before={tag_lf} after={tag_after_test}\n")
        return 1

    # 3. Editing non-test main.go MUST change the hash
    main_go.write_text("package main\n// changed build input\nfunc main() {}\n", encoding="utf-8")
    tag_changed = run_tag()
    if tag_changed == tag_lf:
        sys.stderr.write("modifying main.go did not change release-tag\n")
        return 1

    print("OK")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
