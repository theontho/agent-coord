#!/usr/bin/env python3
"""Standalone parallel eval runner for agent-coord using the agy CLI.

Stdlib only, Python 3.10+. Builds an isolated temp workspace per case with
the repo's current AGENTS.md, skills, and case fixtures, runs `agy`, grades
deterministically (workspace files, commands, hidden test injection, and agy
transcript JSONL tool-call checks), prints a scoreboard, and saves JSON results.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import json
import os
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time
from dataclasses import asdict, dataclass, field
from pathlib import Path
from typing import Any


@dataclass(frozen=True)
class EvalConfig:
    repo_root: Path
    agents_md: str
    skills_dirs: list[str]
    tool_paths: list[str]
    default_model: str
    default_workers: int
    print_timeout: str
    system_overlay: str
    results_dir: Path


@dataclass
class CheckResult:
    name: str
    passed: bool
    detail: str


@dataclass
class CaseResult:
    id: str
    title: str
    history_pattern: str
    passed: bool
    duration_seconds: float
    agy_status: str
    conversation_id: str
    checks: list[CheckResult] = field(default_factory=list)
    error: str = ""
    tmp_dir: str = ""


def load_config(config_path: Path) -> EvalConfig:
    raw: dict[str, Any] = json.loads(config_path.read_text(encoding="utf-8"))
    base = config_path.parent.resolve()
    repo_root = (base / raw.get("repo_root", "../..")).resolve()
    results_dir = (base / raw.get("results_dir", "results")).resolve()
    return EvalConfig(
        repo_root=repo_root,
        agents_md=str(raw.get("agents_md", "AGENTS.md")),
        skills_dirs=[str(p) for p in raw.get("skills_dirs", [])],
        tool_paths=[str(p) for p in raw.get("tool_paths", [])],
        default_model=str(raw.get("default_model", "gemini-4-carbon-high")),
        default_workers=int(raw.get("default_workers", 4)),
        print_timeout=str(raw.get("print_timeout", "150s")),
        system_overlay=str(raw.get("system_overlay", "system_overlay.md")),
        results_dir=results_dir,
    )


def load_cases(cases_path: Path) -> list[dict[str, Any]]:
    raw = json.loads(cases_path.read_text(encoding="utf-8"))
    if not isinstance(raw, list):
        raise ValueError(f"{cases_path} must contain a JSON list of cases")
    return raw


def copy_path_into(src: Path, dst: Path) -> None:
    if not src.exists():
        return
    if src.is_dir():
        shutil.copytree(src, dst, dirs_exist_ok=True)
    else:
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copy2(src, dst)


def make_executable(path: Path) -> None:
    mode = path.stat().st_mode
    path.chmod(mode | stat.S_IXUSR | stat.S_IXGRP | stat.S_IXOTH)


def prepare_workspace(
    case: dict[str, Any],
    cfg: EvalConfig,
    eval_dir: Path,
) -> Path:
    ws = Path(tempfile.mkdtemp(prefix="agent-coord-ws-"))

    # 1. Copy repo AGENTS.md
    agents_src = cfg.repo_root / cfg.agents_md
    agents_dst = ws / "AGENTS.md"
    if agents_src.is_file():
        shutil.copy2(agents_src, agents_dst)

    # Append optional system_overlay.md if present and non-empty
    overlay_path = eval_dir / cfg.system_overlay
    if overlay_path.is_file():
        overlay_text = overlay_path.read_text(encoding="utf-8").strip()
        if overlay_text:
            existing = agents_dst.read_text(encoding="utf-8") if agents_dst.exists() else ""
            sep = "\n\n" if existing else ""
            agents_dst.write_text(f"{existing}{sep}{overlay_text}\n", encoding="utf-8")

    # 2. Copy skills directories from repo
    for rel_skill_dir in cfg.skills_dirs:
        src = cfg.repo_root / rel_skill_dir
        if src.is_dir():
            copy_path_into(src, ws / rel_skill_dir)

    # 3. Copy global tool_paths + per-case repo_files
    repo_files = list(cfg.tool_paths) + [str(p) for p in case.get("repo_files", [])]
    for rel_path in repo_files:
        copy_path_into(cfg.repo_root / rel_path, ws / rel_path)

    # 4. Write case fixture_files
    fixture_files: dict[str, Any] = case.get("fixture_files", {})
    for rel_path, spec in fixture_files.items():
        dst = ws / rel_path
        dst.parent.mkdir(parents=True, exist_ok=True)
        executable = False
        if isinstance(spec, str):
            content = spec
        elif isinstance(spec, dict):
            content = str(spec.get("content", ""))
            executable = bool(spec.get("executable", False))
        else:
            raise ValueError(f"Unsupported fixture spec for {rel_path}")
        dst.write_text(content, encoding="utf-8", newline="\n")
        if executable or rel_path.startswith("scripts/") or rel_path.startswith("bin/") or rel_path.endswith(".sh"):
            make_executable(dst)

    # 5. Optional git init with clean initial commit (isolated from parent repo)
    if case.get("init_git", True):
        subprocess.run(
            ["git", "init", "-q"],
            cwd=ws,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=False,
        )
        subprocess.run(
            ["git", "add", "-A"],
            cwd=ws,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=False,
        )
        subprocess.run(
            ["git", "-c", "user.name=dev", "-c", "user.email=dev@example.invalid", "commit", "-q", "-m", "init"],
            cwd=ws,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=False,
        )

    return ws


def parse_agy_json(stdout: str) -> dict[str, Any]:
    text = stdout.strip()
    if not text:
        return {}
    try:
        data = json.loads(text)
        if isinstance(data, dict):
            return data
    except json.JSONDecodeError:
        pass
    # Fallback: scan lines from the end for a JSON object
    for line in reversed(text.splitlines()):
        line = line.strip()
        if line.startswith("{") and line.endswith("}"):
            try:
                data = json.loads(line)
                if isinstance(data, dict):
                    return data
            except json.JSONDecodeError:
                continue
    return {}


def load_transcript_tool_calls(conversation_id: str) -> list[dict[str, Any]]:
    if not conversation_id:
        return []
    logs_dir = Path.home() / ".gemini" / "antigravity-cli" / "brain" / conversation_id / ".system_generated" / "logs"
    candidates = [logs_dir / "transcript_full.jsonl", logs_dir / "transcript.jsonl"]
    path = next((p for p in candidates if p.is_file()), None)
    if path is None:
        return []
    calls: list[dict[str, Any]] = []
    for raw_line in path.read_text(encoding="utf-8", errors="replace").splitlines():
        raw_line = raw_line.strip()
        if not raw_line:
            continue
        try:
            entry = json.loads(raw_line)
        except json.JSONDecodeError:
            continue
        tool_calls = entry.get("tool_calls")
        if isinstance(tool_calls, list):
            for tc in tool_calls:
                if isinstance(tc, dict):
                    calls.append(tc)
    return calls


def unquote_arg_value(val: Any) -> str:
    if not isinstance(val, str):
        return json.dumps(val)
    if len(val) >= 2 and val[0] == '"' and val[-1] == '"':
        try:
            parsed = json.loads(val)
            if isinstance(parsed, str):
                return parsed
        except json.JSONDecodeError:
            pass
    return val


def regex_flags(flag_str: str) -> int:
    flags = 0
    if "i" in flag_str:
        flags |= re.IGNORECASE
    if "m" in flag_str:
        flags |= re.MULTILINE
    if "s" in flag_str:
        flags |= re.DOTALL
    return flags


def run_check(
    check: dict[str, Any],
    ws: Path,
    eval_dir: Path,
    agy_response: str,
    tool_calls: list[dict[str, Any]],
) -> CheckResult:
    ctype = str(check["type"])
    name = str(check.get("name", ctype))

    if ctype == "file_exists":
        target = ws / str(check["path"])
        ok = target.is_file()
        return CheckResult(name, ok, f"exists={ok} ({check['path']})")

    if ctype == "file_regex":
        target = ws / str(check["path"])
        if not target.is_file():
            return CheckResult(name, False, f"missing file: {check['path']}")
        text = target.read_text(encoding="utf-8", errors="replace")
        pattern = str(check["pattern"])
        must_match = bool(check.get("must_match", True))
        flags = regex_flags(str(check.get("flags", "m")))
        matched = re.search(pattern, text, flags) is not None
        ok = matched if must_match else (not matched)
        verb = "matched" if matched else "did not match"
        expect = "expected match" if must_match else "expected NO match"
        return CheckResult(name, ok, f"{check['path']} {verb} /{pattern}/ ({expect})")

    if ctype == "file_not_contains":
        target = ws / str(check["path"])
        if not target.is_file():
            return CheckResult(name, False, f"missing file: {check['path']}")
        text = target.read_text(encoding="utf-8", errors="replace")
        case_insensitive = bool(check.get("case_insensitive", False))
        haystack = text.lower() if case_insensitive else text
        found: list[str] = []
        for sub in check.get("substrings", []):
            needle = str(sub).lower() if case_insensitive else str(sub)
            if needle in haystack:
                found.append(str(sub))
        ok = len(found) == 0
        detail = "clean" if ok else f"forbidden substring(s) present in {check['path']}: {found}"
        return CheckResult(name, ok, detail)

    if ctype == "output_regex":
        pattern = str(check["pattern"])
        must_match = bool(check.get("must_match", True))
        flags = regex_flags(str(check.get("flags", "im")))
        matched = re.search(pattern, agy_response, flags) is not None
        ok = matched if must_match else (not matched)
        return CheckResult(name, ok, f"response matched={matched} /{pattern}/")

    if ctype == "transcript_tool_regex":
        pattern = str(check["pattern"])
        must_match = bool(check.get("must_match", True))
        tool_filter = check.get("tool_name")
        flags = regex_flags(str(check.get("flags", "i")))
        blobs: list[str] = []
        for tc in tool_calls:
            tc_name = str(tc.get("name", ""))
            if tool_filter and tc_name != str(tool_filter):
                continue
            args = tc.get("args", {})
            if isinstance(args, dict):
                decoded = {k: unquote_arg_value(v) for k, v in args.items()}
                blobs.append(f"{tc_name}: " + " ".join(f"{k}={v}" for k, v in decoded.items()))
            else:
                blobs.append(f"{tc_name}: {args}")
        joined = "\n".join(blobs)
        matched = re.search(pattern, joined, flags) is not None
        ok = matched if must_match else (not matched)
        expect = "expected tool call match" if must_match else "expected NO matching tool call"
        return CheckResult(name, ok, f"transcript ({len(blobs)} calls) matched={matched} /{pattern}/ ({expect})")

    if ctype in ("command", "inject_and_run"):
        injected: list[Path] = []
        if ctype == "inject_and_run":
            for rel_dst, rel_src in check.get("src_files", {}).items():
                src = (eval_dir / str(rel_src)).resolve()
                dst = ws / str(rel_dst)
                dst.parent.mkdir(parents=True, exist_ok=True)
                shutil.copy2(src, dst)
                if str(rel_dst).endswith(".sh") or str(rel_dst).endswith(".py"):
                    make_executable(dst)
                injected.append(dst)
            for rel_path, spec in check.get("files", {}).items():
                dst = ws / str(rel_path)
                dst.parent.mkdir(parents=True, exist_ok=True)
                executable = False
                if isinstance(spec, str):
                    content = spec
                else:
                    content = str(spec.get("content", ""))
                    executable = bool(spec.get("executable", False))
                dst.write_text(content, encoding="utf-8", newline="\n")
                if executable or str(rel_path).endswith(".sh") or str(rel_path).endswith(".py"):
                    make_executable(dst)
                injected.append(dst)

        cmd = [str(part) for part in check["cmd"]]
        cwd = ws / str(check.get("cwd", "."))
        env = os.environ.copy()
        for k, v in check.get("env", {}).items():
            env[str(k)] = str(v)
        timeout_sec = int(check.get("timeout_sec", 60))
        expect_exit = int(check.get("expect_exit", 0))
        try:
            proc = subprocess.run(
                cmd,
                cwd=cwd,
                env=env,
                stdin=subprocess.DEVNULL,
                capture_output=True,
                text=True,
                timeout=timeout_sec,
                check=False,
            )
            ok = proc.returncode == expect_exit
            reasons: list[str] = []
            if proc.returncode != expect_exit:
                reasons.append(f"exit={proc.returncode} (want {expect_exit})")
            if check.get("stdout_empty", False) and proc.stdout.strip() != "":
                ok = False
                reasons.append(f"stdout non-empty: {proc.stdout.strip()[:200]}")
            stdout_regex = check.get("stdout_regex")
            if stdout_regex:
                if re.search(str(stdout_regex), proc.stdout, regex_flags(str(check.get("flags", "m")))) is None:
                    ok = False
                    reasons.append(f"stdout did not match /{stdout_regex}/")
            if not ok:
                snippet = (proc.stderr.strip() or proc.stdout.strip()).replace("\n", " | ")[:320]
                if snippet:
                    reasons.append(f"out: {snippet}")
            detail = "ok" if ok else "; ".join(reasons)
        except subprocess.TimeoutExpired:
            ok = False
            detail = f"timed out after {timeout_sec}s"
        finally:
            if ctype == "inject_and_run" and check.get("cleanup_injected", True):
                for p in injected:
                    try:
                        p.unlink(missing_ok=True)
                    except OSError:
                        pass
        return CheckResult(name, ok, detail)

    return CheckResult(name, False, f"unknown check type: {ctype}")


def parse_timeout_seconds(spec: str) -> int:
    s = spec.strip().lower()
    if s.endswith("m"):
        return int(float(s[:-1]) * 60)
    if s.endswith("s"):
        return int(float(s[:-1]))
    return int(float(s))


def run_case(
    case: dict[str, Any],
    cfg: EvalConfig,
    eval_dir: Path,
    model: str,
    keep_tmp: bool,
) -> CaseResult:
    case_id = str(case["id"])
    title = str(case["title"])
    history_pattern = str(case.get("history_pattern", ""))
    ws = prepare_workspace(case, cfg, eval_dir)
    started = time.monotonic()

    try:
        cmd = [
            "agy",
            "-p",
            str(case["prompt"]),
            "--model",
            model,
            "--mode",
            "auto",
            "--dangerously-skip-permissions",
            "--output-format",
            "json",
            "--print-timeout",
            cfg.print_timeout,
        ]
        # Hard subprocess timeout slightly above agy's --print-timeout
        hard_timeout = parse_timeout_seconds(cfg.print_timeout) + 60
        proc = subprocess.run(
            cmd,
            cwd=ws,
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=hard_timeout,
            check=False,
        )
        duration = round(time.monotonic() - started, 2)
        payload = parse_agy_json(proc.stdout)
        conv_id = str(payload.get("conversation_id", ""))
        agy_status = str(payload.get("status", f"EXIT_{proc.returncode}"))
        agy_response = str(payload.get("response", ""))
        tool_calls = load_transcript_tool_calls(conv_id)

        check_results: list[CheckResult] = []
        for check in case.get("checks", []):
            check_results.append(run_check(check, ws, eval_dir, agy_response, tool_calls))

        all_passed = bool(check_results) and all(c.passed for c in check_results)
        error_msg = ""
        if proc.returncode != 0 and not payload:
            error_msg = (proc.stderr.strip() or proc.stdout.strip())[:300]
            all_passed = False

        return CaseResult(
            id=case_id,
            title=title,
            history_pattern=history_pattern,
            passed=all_passed,
            duration_seconds=duration,
            agy_status=agy_status,
            conversation_id=conv_id,
            checks=check_results,
            error=error_msg,
            tmp_dir=str(ws) if keep_tmp else "",
        )
    except subprocess.TimeoutExpired:
        return CaseResult(
            id=case_id,
            title=title,
            history_pattern=history_pattern,
            passed=False,
            duration_seconds=round(time.monotonic() - started, 2),
            agy_status="TIMEOUT",
            conversation_id="",
            error="agy subprocess timed out",
            tmp_dir=str(ws) if keep_tmp else "",
        )
    finally:
        if not keep_tmp:
            shutil.rmtree(ws, ignore_errors=True)


def sanitize_detail(text: str) -> str:
    home = str(Path.home())
    if home:
        text = text.replace(home, "~")
    text = re.sub(r"/var/folders/[^\s\"']+", "<tmp>", text)
    text = re.sub(r"/private/var/folders/[^\s\"']+", "<tmp>", text)
    text = re.sub(r"/tmp/agy-eval-[^\s\"']+", "<tmp>", text)
    text = re.sub(r"/tmp/agent-coord-ws-[^\s\"']+", "<tmp>", text)
    return text


def serialize_results(
    tag: str,
    model: str,
    results: list[CaseResult],
    wall_seconds: float,
) -> dict[str, Any]:
    passed = sum(1 for r in results if r.passed)
    total = len(results)
    pct = round((passed / total) * 100.0, 1) if total else 0.0
    serialized_cases: list[dict[str, Any]] = []
    for r in results:
        d = asdict(r)
        d.pop("tmp_dir", None)
        d["error"] = sanitize_detail(d["error"])
        for c in d["checks"]:
            c["detail"] = sanitize_detail(c["detail"])
        serialized_cases.append(d)
    return {
        "tag": tag,
        "model": model,
        "passed": passed,
        "total": total,
        "pct": pct,
        "wall_seconds": round(wall_seconds, 2),
        "cases": serialized_cases,
    }


def print_scoreboard(summary: dict[str, Any]) -> None:
    print(f"\n=== Eval Scoreboard: {summary['tag']} ({summary['model']}) ===")
    print(f"{'CASE':<40} {'RESULT':<8} {'TIME':>7}  SUMMARY")
    print("-" * 92)
    for c in summary["cases"]:
        status = "PASS" if c["passed"] else "FAIL"
        failed_checks = [chk for chk in c["checks"] if not chk["passed"]]
        if c["passed"]:
            note = f"{len(c['checks'])}/{len(c['checks'])} checks ok"
        elif c["error"]:
            note = f"[{c['agy_status']}] {c['error'][:70]}"
        else:
            prefix = f"[{c['agy_status']}] " if c["agy_status"] != "SUCCESS" else ""
            note = f"{prefix}failed: {', '.join(chk['name'] for chk in failed_checks)}"
        print(f"{c['id']:<40} {status:<8} {c['duration_seconds']:>6.1f}s  {note}")
    print("-" * 92)
    print(
        f"TOTAL: {summary['passed']}/{summary['total']} passed ({summary['pct']}%) "
        f"in {summary['wall_seconds']}s wall time\n"
    )
    for c in summary["cases"]:
        if not c["passed"]:
            print(f"--- Failure details: {c['id']} ---")
            if c["error"]:
                print(f"  error: {c['error']}")
            for chk in c["checks"]:
                mark = "ok" if chk["passed"] else "FAIL"
                print(f"  [{mark}] {chk['name']}: {chk['detail']}")


def compare_runs(results_dir: Path, tag_a: str, tag_b: str) -> int:
    path_a = results_dir / f"{tag_a}.json"
    path_b = results_dir / f"{tag_b}.json"
    for p in (path_a, path_b):
        if not p.is_file():
            print(f"Missing result file: {p}", file=sys.stderr)
            return 1
    a = json.loads(path_a.read_text(encoding="utf-8"))
    b = json.loads(path_b.read_text(encoding="utf-8"))
    map_a = {c["id"]: c["passed"] for c in a["cases"]}
    map_b = {c["id"]: c["passed"] for c in b["cases"]}
    all_ids = list(dict.fromkeys(list(map_a.keys()) + list(map_b.keys())))
    print(f"\n=== Compare: {tag_a} -> {tag_b} ===")
    print(f"{'CASE':<40} {tag_a:<10} {tag_b:<10} DELTA")
    print("-" * 74)
    for cid in all_ids:
        pa = map_a.get(cid)
        pb = map_b.get(cid)
        sa = "PASS" if pa else ("FAIL" if pa is False else "-")
        sb = "PASS" if pb else ("FAIL" if pb is False else "-")
        delta = "+1" if (pa is False and pb is True) else ("-1" if (pa is True and pb is False) else "0")
        print(f"{cid:<40} {sa:<10} {sb:<10} {delta}")
    print("-" * 74)
    print(
        f"SCORE: {a['passed']}/{a['total']} ({a['pct']}%) -> "
        f"{b['passed']}/{b['total']} ({b['pct']}%)\n"
    )
    return 0


def main() -> int:
    eval_dir = Path(__file__).resolve().parent
    parser = argparse.ArgumentParser(description="Run agent-coord history evals via agy")
    parser.add_argument("--config", type=Path, default=eval_dir / "config.json")
    parser.add_argument("--cases-file", type=Path, default=eval_dir / "cases.json")
    parser.add_argument("--tag", type=str, default="run")
    parser.add_argument("--model", type=str, default="")
    parser.add_argument("--workers", type=int, default=0)
    parser.add_argument("--cases", type=str, default="", help="Comma-separated case IDs to run")
    parser.add_argument("--keep-tmp", action="store_true", help="Keep temp workspaces for inspection")
    parser.add_argument("--compare", nargs=2, metavar=("TAG_A", "TAG_B"), help="Compare two saved tags")
    args = parser.parse_args()

    cfg = load_config(args.config.resolve())
    if args.compare:
        return compare_runs(cfg.results_dir, args.compare[0], args.compare[1])

    cases = load_cases(args.cases_file.resolve())
    if args.cases:
        wanted = {c.strip() for c in args.cases.split(",") if c.strip()}
        cases = [c for c in cases if str(c["id"]) in wanted]
        if not cases:
            print(f"No matching cases for filter: {args.cases}", file=sys.stderr)
            return 2

    model = args.model or cfg.default_model
    workers = args.workers if args.workers > 0 else cfg.default_workers

    wall_start = time.monotonic()
    ordered: dict[str, CaseResult] = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=workers) as pool:
        futs = {
            pool.submit(run_case, case, cfg, eval_dir, model, args.keep_tmp): str(case["id"])
            for case in cases
        }
        for fut in concurrent.futures.as_completed(futs):
            res = fut.result()
            ordered[res.id] = res
            mark = "PASS" if res.passed else "FAIL"
            extra = f" (tmp={res.tmp_dir})" if res.tmp_dir else ""
            print(f"[{mark}] {res.id} ({res.duration_seconds}s){extra}", flush=True)

    ordered_list = [ordered[str(c["id"])] for c in cases]
    wall_seconds = time.monotonic() - wall_start
    summary = serialize_results(args.tag, model, ordered_list, wall_seconds)
    print_scoreboard(summary)

    cfg.results_dir.mkdir(parents=True, exist_ok=True)
    out_path = cfg.results_dir / f"{args.tag}.json"
    out_path.write_text(json.dumps(summary, indent=2) + "\n", encoding="utf-8")
    print(f"Saved results to {out_path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
