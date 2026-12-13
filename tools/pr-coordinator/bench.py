#!/usr/bin/env python3
"""Benchmark pr-coord (--help, status, lifecycle, tests) on synthetic fixture data.

Builds the current working tree alongside any requested Git revisions (default:
the 1:1 port efac370 when present in this repository) and reports median wall
time and peak RSS for each command.
"""
from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import platform
import re
import shlex
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
from pathlib import Path


def write_json(path: Path, obj: object, indent: int | None = None) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    if indent is None:
        text = json.dumps(obj, separators=(",", ":"))
    else:
        text = json.dumps(obj, indent=indent)
    path.write_text(text, encoding="utf-8")


def generate_fixture(
    root: Path,
    *,
    runs: int,
    jobs_per_run: int,
    reports: int,
    cases_per_report: int,
    prs: int,
    with_activity_file: bool,
) -> tuple[Path, Path, Path]:
    """Create a self-contained synthetic project checkout, config, data dir and stubs."""
    checkout = root / "checkout"
    data = root / "data"
    stubs = root / "stubs"
    cfg_path = root / "project.toml"

    # 1. Synthetic Git checkout with workflows, Python source and test files.
    checkout.mkdir(parents=True, exist_ok=True)
    if not (checkout / ".git").exists():
        subprocess.run(["git", "init", "-q", "-b", "main"], cwd=checkout, check=True)
        subprocess.run(["git", "config", "user.email", "bench@example.com"], cwd=checkout, check=True)
        subprocess.run(["git", "config", "user.name", "Bench"], cwd=checkout, check=True)
        (checkout / ".github" / "workflows").mkdir(parents=True, exist_ok=True)
        for wf in ("checks.yml", "nightly.yml", "release.yml"):
            (checkout / ".github" / "workflows" / wf).write_text(
                f"name: {wf}\non:\n  pull_request:\njobs:\n  test:\n    runs-on: ubuntu-latest\n",
                encoding="utf-8",
            )
        (checkout / "src" / "pkg").mkdir(parents=True, exist_ok=True)
        (checkout / "tests").mkdir(parents=True, exist_ok=True)
        for m in range(25):
            (checkout / "src" / "pkg" / f"mod_{m:02d}.py").write_text(
                f"VALUE = {m}\n", encoding="utf-8"
            )
        for f in range(60):
            (checkout / "tests" / f"test_mod_{f:02d}.py").write_text(
                f"import pkg.mod_{f % 25:02d}\n\ndef test_smoke():\n    assert True\n",
                encoding="utf-8",
            )
        subprocess.run(["git", "add", "."], cwd=checkout, check=True)
        subprocess.run(["git", "commit", "-q", "-m", "initial"], cwd=checkout, check=True)

    # 2. Stub binaries for gh, ssh, rsync so benchmarks stay offline and deterministic.
    stubs.mkdir(parents=True, exist_ok=True)
    for name in ("ssh", "rsync"):
        p = stubs / name
        p.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        p.chmod(0o755)
    gh_stub = stubs / "gh"
    gh_stub.write_text(
        "#!/bin/sh\n"
        'case "$*" in\n'
        '  *graphql*) echo \'{"data":{"repository":{}}}\' ;;\n'
        '  *actions/runs*) echo \'[{"workflow_runs":[]}]\' ;;\n'
        '  *check-runs*) echo \'[{"check_runs":[]}]\' ;;\n'
        '  *statuses*) echo \'[[]]\' ;;\n'
        "  *) echo '[]' ;;\n"
        "esac\n",
        encoding="utf-8",
    )
    gh_stub.chmod(0o755)

    # 3. Project configuration.
    cfg_path.write_text(
        f"""[github]
repo = "example/project"
owner = "owner-login"
tracked_authors = ["owner-login", "app/dependabot"]
base_branch = "main"
remote = "origin"

[paths]
checkout = "{checkout}"
worktree_root = "{root / 'worktrees'}"
data_dir = "{data}"

[lane]
generated = ['generated/.*', 'tools/regenerate\\.py']

[landing]
required_checks = ["required"]
aggregate_checks = ["required"]

[drafts]
required_statuses = ["local-ci/generic", "local-ci/linux-x64"]

[hosts.controller]
display = "Controller"
checkout = "{checkout}"
platform = "linux-x64"
cores = 8
roles = ["coordinator", "certification"]

[hosts.worker]
ssh = "worker-alias"
checkout = "{checkout}"
platform = "linux-x64"
cores = 16
roles = ["certification", "rt"]

[certification]
default_targets = ["generic", "linux"]
generic_args = ["--generic-only"]
linux_args = ["--platform-only"]

[certification.slots]
generic = ["controller"]
linux = ["worker", "controller"]

[tests]
activity_days = 7
report_days = 14
artifact_pattern = 'junit-(.+)'
artifact_xml_names = ["junit.xml"]
test_roots = ["tests"]
test_file_pattern = 'tests/(?:[^/]+/)*test_[^/]+\\.py'
source_roots = ["src"]
python_import_roots = ["src"]
nightly_workflows = ["nightly.yml"]
release_workflows = ["release.yml"]
priority_workflows = ["checks.yml"]

[tests.areas]
core = '^tests/test_mod_[01]'
cli = '^tests/test_mod_[23]'
io = '^tests/test_mod_[45]'

[tests.hosted_workflows."checks.yml"]
pull_request = "ready"
merge_group = "queue"

[tests.hosted_workflows."nightly.yml"]
schedule = "nightly"
""",
        encoding="utf-8",
    )

    data.mkdir(parents=True, exist_ok=True)
    (data / "locks").mkdir(exist_ok=True)
    write_json(data / "format.json", {"version": 1})

    now = int(time.time())
    now_utc = dt.datetime.fromtimestamp(now, tz=dt.timezone.utc)
    ts_created = (now_utc - dt.timedelta(hours=18)).strftime("%Y-%m-%dT%H:%M:%SZ")
    ts_commit = (now_utc - dt.timedelta(hours=17)).strftime("%Y-%m-%dT%H:%M:%SZ")
    ts_ready = (now_utc - dt.timedelta(hours=16)).strftime("%Y-%m-%dT%H:%M:%SZ")
    ts_run_start = (now_utc - dt.timedelta(hours=15, minutes=50)).strftime("%Y-%m-%dT%H:%M:%SZ")
    ts_run_end = (now_utc - dt.timedelta(hours=15, minutes=40)).strftime("%Y-%m-%dT%H:%M:%SZ")
    ts_merged = (now_utc - dt.timedelta(hours=6)).strftime("%Y-%m-%dT%H:%M:%SZ")

    # 4. state.json and train.json.
    state_obj = {
        "updated": now_utc.strftime("%Y-%m-%d %H:%M"),
        "headline": "Landing backlog",
        "prs": [
            {
                "number": 1000 + i,
                "title": f"Fix issue #{1000 + i} in subsystem {i % 10}",
                "stage": ["ready", "review", "cert", "queue", "merged"][i % 5],
                "machine": ["controller", "worker", ""][i % 3],
                "note": "" if i % 4 == 0 else f"waiting on check {i}",
            }
            for i in range(prs)
        ],
        "machines": [
            {"name": "controller", "os": "linux", "status": "busy", "task": "cert #1001"},
            {"name": "worker", "os": "linux", "status": "idle", "task": ""},
        ],
        "log": [
            [
                f"2026-12-13 {i // 60:02d}:{i % 60:02d}",
                f"Processed PR #{1000 + (i % max(1, prs))} stage update",
            ]
            for i in range(400)
        ],
        "certs": [
            {
                "pr": 1000 + i,
                "target": "linux" if i % 2 else "generic",
                "status": "passed" if i % 5 else "running",
                "sha": f"{i:040x}",
                "host": "worker" if i % 2 else "controller",
                "at": "2026-12-13 09:30",
                "pid": 10000 + i,
            }
            for i in range(150)
        ],
        "agents": [
            {
                "name": f"impl-{i}",
                "status": "running",
                "started": "2026-12-13 08:00",
                "at": "2026-12-13 09:55",
                "pr": f"#{1000 + i}",
                "task": f"Implement fix for #{1000 + i}",
                "machine": "worker",
            }
            for i in range(40)
        ],
        "runs": [
            {
                "id": f"rt-{i:04d}",
                "status": "passed",
                "started": "2026-12-13 08:15",
                "at": "2026-12-13 08:25",
                "host": "worker",
                "cmd": "pytest -q tests/test_mod_01.py",
                "label": f"rt-pr-{1000 + i}",
            }
            for i in range(120)
        ],
        "hosts": {
            "controller": {
                "reachable": True,
                "activity_known": True,
                "leases": [
                    {
                        "id": f"L{i}",
                        "state": "held",
                        "cores": 4,
                        "mem": "8G",
                        "minutes": 12,
                        "label": f"cert-pr-{1000 + i}",
                        "warnings": [],
                    }
                    for i in range(10)
                ],
                "locks": ["cert"],
                "summary": "4/8 cores",
            },
            "worker": {
                "reachable": True,
                "activity_known": True,
                "leases": [
                    {
                        "id": f"W{i}",
                        "state": "held",
                        "cores": 2,
                        "mem": "4G",
                        "minutes": 5,
                        "label": f"rt-{i}",
                        "warnings": [],
                    }
                    for i in range(10)
                ],
                "locks": [],
                "summary": "8/16 cores",
            },
        },
        "hosts_at": now_utc.strftime("%Y-%m-%d %H:%M"),
        "hosts_observed_at": float(now - 30),
        "controller_locks": [],
        "host_idle": {"worker": {"since": None, "id": ""}},
        "runners": {
            "running": {"linux": 4, "macos": 2, "windows": 1},
            "waiting": {"linux": 1, "macos": 0, "windows": 0},
            "by_kind": {"ready": 5, "queue": 2},
            "oldest_wait_min": {"linux": 2.5},
            "at": now_utc.strftime("%Y-%m-%d %H:%M"),
        },
        "runner_history": [
            [f"2026-12-13 {i // 60:02d}:{i % 60:02d}", float(i % 10), float(i % 3)]
            for i in range(1440)
        ],
    }
    write_json(data / "state.json", state_obj, indent=1)

    train_rows = [
        {
            "pr": 1000 + i,
            "head": f"{i:040x}",
            "worktree": str(root / "worktrees" / f"pr-{1000 + i}"),
            "stage": "queued" if i < 15 else "merged",
            "added": "2026-12-13 08:00",
            "token": f"tok-{i:04d}",
            "note": "" if i % 2 else "in merge queue",
            "at": "2026-12-13 09:50",
        }
        for i in range(min(60, prs))
    ]
    write_json(data / "train.json", train_rows, indent=1)

    # 5. Warm lifecycle-cache.json and triage.jsonl (fresh timestamps so gh is not hit).
    cache_at = now + 3600
    lc_cache: dict[str, object] = {
        "merge_groups": {"at": cache_at, "value": []},
    }
    triage_lines = []
    for i in range(prs):
        pr_num = 1000 + i
        triage_lines.append(json.dumps({"n": pr_num, "title": f"PR {pr_num}"}))
        head_sha = f"{i:040x}"
        is_open = i < prs // 3
        lc_cache[f"pr:{pr_num}"] = {
            "at": cache_at,
            "value": {
                "title": f"Fix issue #{pr_num}",
                "state": "OPEN" if is_open else "MERGED",
                "isDraft": False,
                "createdAt": ts_created,
                "mergedAt": None if is_open else ts_merged,
                "closedAt": None if is_open else ts_merged,
                "headRefName": f"fix-{pr_num}",
                "headRefOid": head_sha,
                "author": {"login": "owner-login"},
                "events": [
                    {
                        "__typename": "PullRequestCommit",
                        "commit": {"oid": head_sha, "committedDate": ts_commit, "pushedDate": ts_commit},
                    },
                    {"__typename": "ReadyForReviewEvent", "createdAt": ts_ready},
                ],
            },
        }
        run_id = 500000 + i
        lc_cache[f"branch:{pr_num}:fix-{pr_num}"] = {
            "at": cache_at,
            "value": [
                {
                    "id": run_id,
                    "name": "checks",
                    "path": ".github/workflows/checks.yml",
                    "event": "pull_request",
                    "head_sha": head_sha,
                    "head_branch": f"fix-{pr_num}",
                    "created_at": ts_run_start,
                    "run_started_at": ts_run_start,
                    "updated_at": ts_run_end,
                    "status": "completed",
                    "conclusion": "success",
                    "run_attempt": 1,
                    "html_url": f"https://github.com/example/project/actions/runs/{run_id}",
                }
            ],
        }
        lc_cache[f"jobs:{run_id}:1"] = {
            "at": cache_at,
            "value": [
                {
                    "id": run_id * 100 + j,
                    "name": f"linux / test-{j}",
                    "status": "completed",
                    "conclusion": "success",
                    "created_at": ts_run_start,
                    "started_at": ts_run_start,
                    "completed_at": ts_run_end,
                    "labels": ["ubuntu-latest"],
                    "run_attempt": 1,
                    "runner_name": "GitHub Actions 1",
                    "html_url": f"https://github.com/example/project/actions/runs/{run_id}/job/{run_id * 100 + j}",
                }
                for j in range(12)
            ],
        }
        lc_cache[f"statuses:{head_sha}"] = {"at": cache_at, "value": []}
        lc_cache[f"checks:{head_sha}"] = {"at": cache_at, "value": []}
    write_json(data / "lifecycle-cache.json", lc_cache)
    (data / "triage.jsonl").write_text("\n".join(triage_lines) + "\n", encoding="utf-8")

    # 6. tests_inventory_run_list.json + tests_inventory_runs/*.json.
    runs_dir = data / "tests_inventory_runs"
    runs_dir.mkdir(exist_ok=True)
    ann_dir = data / "tests_inventory_annotations"
    ann_dir.mkdir(exist_ok=True)

    run_list = []
    workflows = [
        (".github/workflows/checks.yml", "pull_request"),
        (".github/workflows/checks.yml", "merge_group"),
        (".github/workflows/nightly.yml", "schedule"),
        (".github/workflows/checks.yml", "push"),
    ]
    job_names = [
        "linux / unit / shard-1",
        "linux / unit / shard-2",
        "linux / integration / shard-1",
        "linux / integration / shard-2",
        "macos / unit / shard-1",
        "macos / unit / shard-2",
        "windows / unit / shard-1",
        "windows / unit / shard-2",
        "linux / lint",
        "linux / typecheck",
        "linux / build",
        "macos / build",
        "windows / build",
        "required",
        "linux / docs",
        "linux / packaging",
    ]
    for r in range(runs):
        wf_path, event = workflows[r % len(workflows)]
        run_id = 10000000 + r
        pr_num = 1000 + (r % 200)
        sha = f"{(r // 3):040x}"
        day = 1 + (r % 12)
        hour = (r // 12) % 24
        minute = (r // 288) % 60
        created = f"2026-12-{day:02d}T{hour:02d}:{minute:02d}:00Z"
        skipped = r % 20 == 0
        run_rec: dict[str, object] = {
            "id": run_id,
            "name": "checks",
            "path": wf_path,
            "event": event,
            "status": "completed",
            "conclusion": "skipped" if skipped else ("failure" if r % 15 == 1 else "success"),
            "run_attempt": 1,
            "head_branch": "main" if event == "push" else f"pr-{pr_num}-branch",
            "head_sha": sha,
            "created_at": created,
            "pull_requests": [{"number": pr_num}] if event == "pull_request" else [],
        }
        run_list.append(run_rec)
        if skipped:
            continue
        jobs = []
        for j in range(jobs_per_run):
            jid = run_id * 100 + j
            failed = r % 15 == 1 and j == 0
            end_min = min(59, minute + 3 + (j % 7))
            jobs.append(
                {
                    "id": jid,
                    "name": job_names[j % len(job_names)],
                    "conclusion": "failure" if failed else "success",
                    "started_at": f"2026-12-{day:02d}T{hour:02d}:{minute:02d}:05Z",
                    "completed_at": f"2026-12-{day:02d}T{hour:02d}:{end_min:02d}:35Z",
                    "runner_name": f"GitHub Actions {1 + (j % 8)}",
                    "runner_group_name": "Default",
                    "check_run_url": f"https://api.github.com/repos/example/project/check-runs/{jid}",
                }
            )
            if failed and r < 1500:
                write_json(ann_dir / f"{jid}.json", ["AssertionError: expected 1 == 2"])
        write_json(runs_dir / f"{run_id}-1.json", jobs)
        if with_activity_file:
            run_rec["attempts"] = {"1": jobs}

    write_json(
        data / "tests_inventory_run_list.json",
        {
            "collected_at": "2026-12-13T10:00:00Z",
            "runs": [{k: v for k, v in r.items() if k != "attempts"} for r in run_list],
        },
    )
    if with_activity_file:
        write_json(
            data / "tests_inventory_activity.json",
            {"collected_at": "2026-12-13T10:00:00Z", "runs": run_list, "errors": []},
        )

    # 7. tests_inventory_reports.json.
    report_rows = []
    stages = ["ready", "queue", "nightly", "local"]
    lanes = ["ubuntu-24.04", "macos-15", "windows-2022"]
    for i in range(reports):
        stage = stages[i % len(stages)]
        lane = lanes[i % len(lanes)]
        pr_num = 1000 + (i % 50)
        sha = f"{(i // 2):040x}"
        day = 1 + (i % 12)
        hour = (i // 12) % 24
        cases = []
        for c in range(cases_per_report):
            file_idx = c % 60
            outcome = "pass"
            fp = ""
            if c % 97 == 0 and i % 4 == 0:
                outcome = "fail"
                fp = f"deadbeef{c:08x}"
            elif c % 31 == 0:
                outcome = "skip"
            cases.append(
                [
                    f"tests/test_mod_{file_idx:02d}.py",
                    f"TestSuite::test_case_{c:04d}[param-{c % 5}]",
                    outcome,
                    round(0.05 + (c % 20) * 0.13, 4),
                    False,
                    fp,
                ]
            )
        report_rows.append(
            {
                "id": f"artifact:{900000 + i}",
                "run": str(10000000 + i),
                "source": "controller" if stage == "local" else "GitHub Actions",
                "stage": stage,
                "lane": lane,
                "sha": sha,
                "observed_sha": sha,
                "pr": 0 if stage == "local" else pr_num,
                "at": f"2026-12-{day:02d}T{hour:02d}:00:00Z",
                "tests": cases,
            }
        )
    write_json(
        data / "tests_inventory_reports.json",
        {
            "from": "2026-11-29T10:00:00Z",
            "to": "2026-12-13T10:00:00Z",
            "sources": [
                {
                    "source": "GitHub Actions",
                    "reports": reports,
                    "selected": {"ready": 40, "queue": 40, "nightly": 40},
                    "errors": 0,
                }
            ],
            "reports": report_rows,
        },
    )
    return cfg_path, data, stubs


def git_has_commit(repo_root: Path, ref: str) -> bool:
    r = subprocess.run(
        ["git", "rev-parse", "--verify", f"{ref}^{{commit}}"],
        cwd=repo_root,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    return r.returncode == 0


def build_ref(repo_root: Path, ref: str, build_root: Path) -> Path:
    safe = re.sub(r"[^A-Za-z0-9._-]+", "_", ref)
    out = build_root / f"pr-coord-{safe}"
    if ref == "WORKTREE":
        src_dir = repo_root / "tools" / "pr-coordinator"
    else:
        src_base = build_root / f"src-{safe}"
        src_base.mkdir(parents=True, exist_ok=True)
        archive = subprocess.Popen(
            ["git", "archive", ref, "tools/pr-coordinator"],
            cwd=repo_root,
            stdout=subprocess.PIPE,
        )
        subprocess.run(["tar", "-x", "-C", str(src_base)], stdin=archive.stdout, check=True)
        if archive.wait() != 0:
            raise RuntimeError(f"git archive failed for {ref}")
        src_dir = src_base / "tools" / "pr-coordinator"
    subprocess.run(["go", "build", "-o", str(out), "."], cwd=src_dir, check=True)
    return out


def measure_rss_mb(argv: list[str], env: dict[str, str]) -> float | None:
    system = platform.system()
    if system == "Darwin" and Path("/usr/bin/time").exists():
        r = subprocess.run(
            ["/usr/bin/time", "-l", *argv],
            env=env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
            check=True,
        )
        m = re.search(r"(\d+)\s+maximum resident set size", r.stderr)
        return int(m.group(1)) / (1024 * 1024) if m else None
    if system == "Linux" and Path("/usr/bin/time").exists():
        r = subprocess.run(
            ["/usr/bin/time", "-v", *argv],
            env=env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
            check=True,
        )
        m = re.search(r"Maximum resident set size \(kbytes\):\s*(\d+)", r.stderr)
        return int(m.group(1)) / 1024 if m else None
    return None


def bench_command(
    argv: list[str], env: dict[str, str], *, warmup: int, runs: int, tmp_dir: Path
) -> tuple[float, float | None]:
    """Return (median_seconds, peak_rss_mb)."""
    rss_mb: float | None = None
    if shutil.which("hyperfine"):
        export = tmp_dir / "hf.json"
        cmd_str = subprocess.list2cmdline(argv) if os.name == "nt" else shlex.join(argv)
        subprocess.run(
            [
                "hyperfine",
                "--warmup",
                str(warmup),
                "--min-runs",
                str(runs),
                "--max-runs",
                str(max(runs, 20 if runs >= 10 else runs)),
                "--export-json",
                str(export),
                cmd_str,
            ],
            env=env,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            check=True,
        )
        res = json.loads(export.read_text(encoding="utf-8"))["results"][0]
        if "summary" in res and "time_wall_clock" in res["summary"]:
            median_s = float(res["summary"]["time_wall_clock"]["median"])
            mem = res["summary"].get("memory_peak_resident")
            if mem and "median" in mem:
                rss_mb = float(mem["median"]) / (1024 * 1024)
        else:
            median_s = float(res["median"])
    else:
        for _ in range(warmup):
            subprocess.run(argv, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)
        times = []
        for _ in range(runs):
            t0 = time.perf_counter()
            subprocess.run(argv, env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=True)
            times.append(time.perf_counter() - t0)
        median_s = statistics.median(times)
    if rss_mb is None:
        rss_mb = measure_rss_mb(argv, env)
    return median_s, rss_mb


def fmt_cell(median_s: float, rss_mb: float | None, *, show_rss: bool) -> str:
    if median_s < 1.0:
        t_str = f"{median_s * 1000:.1f} ms"
    else:
        t_str = f"{median_s:.2f} s"
    if show_rss and rss_mb is not None:
        return f"{t_str}, {rss_mb:.0f} MB"
    return t_str


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument(
        "--compare",
        action="append",
        default=[],
        help="Git revision to compare against the working tree (repeatable; default: efac370 if present)",
    )
    ap.add_argument("--runs", type=int, default=6400, help="Workflow runs in fixture (default: 6400)")
    ap.add_argument("--jobs-per-run", type=int, default=16, help="Jobs per run (default: 16)")
    ap.add_argument("--reports", type=int, default=250, help="JUnit reports in fixture (default: 250)")
    ap.add_argument("--cases-per-report", type=int, default=4000, help="Test cases per report (default: 4000)")
    ap.add_argument("--prs", type=int, default=120, help="PRs in state/lifecycle fixture (default: 120)")
    ap.add_argument(
        "--with-activity-file",
        action="store_true",
        help="Write tests_inventory_activity.json instead of partial tests_inventory_runs/*.json mode",
    )
    ap.add_argument("--keep-dir", type=Path, default=None, help="Keep generated fixture in this directory")
    args = ap.parse_args()

    script_dir = Path(__file__).resolve().parent
    repo_root = script_dir.parent.parent

    refs: list[tuple[str, str]] = []
    if args.compare:
        for ref in args.compare:
            refs.append((ref, ref))
    elif git_has_commit(repo_root, "efac370"):
        refs.append(("Go 1:1 port (efac370)", "efac370"))
    refs.append(("Go current", "WORKTREE"))

    temp_ctx = None
    if args.keep_dir is not None:
        work = args.keep_dir.resolve()
        work.mkdir(parents=True, exist_ok=True)
    else:
        temp_ctx = tempfile.TemporaryDirectory(prefix="pr-coord-bench-")
        work = Path(temp_ctx.name)

    try:
        print(
            f"Generating fixture ({args.runs} runs x {args.jobs_per_run} jobs, "
            f"{args.reports} reports x {args.cases_per_report} cases, {args.prs} PRs)...",
            file=sys.stderr,
        )
        cfg_path, data_dir, stubs_dir = generate_fixture(
            work / "fixture",
            runs=args.runs,
            jobs_per_run=args.jobs_per_run,
            reports=args.reports,
            cases_per_report=args.cases_per_report,
            prs=args.prs,
            with_activity_file=args.with_activity_file,
        )
        bins: list[tuple[str, Path]] = []
        for label, ref in refs:
            print(f"Building {label}...", file=sys.stderr)
            bins.append((label, build_ref(repo_root, ref, work / "bin")))

        env = os.environ.copy()
        env["PATH"] = f"{stubs_dir}:{env.get('PATH', '')}"
        common = ["--config", str(cfg_path), "--data-dir", str(data_dir)]
        commands = [
            ("--help", ["--help"], 2, 15, False),
            ("status", [*common, "status"], 2, 15, False),
            ("lifecycle", [*common, "lifecycle"], 1, 5, True),
            ("tests", [*common, "tests"], 1, 3, True),
        ]

        results: dict[str, list[str]] = {name: [] for name, *_ in commands}
        for label, binary in bins:
            for name, cmd_args, warmup, min_runs, show_rss in commands:
                print(f"Benchmarking {label}: {name}...", file=sys.stderr)
                med, rss = bench_command(
                    [str(binary), *cmd_args],
                    env,
                    warmup=warmup,
                    runs=min_runs,
                    tmp_dir=work,
                )
                results[name].append(fmt_cell(med, rss, show_rss=show_rss))

        headers = ["command", *[label for label, _ in bins]]
        rows = [[name, *results[name]] for name, *_ in commands]
        widths = [max(len(headers[i]), *(len(r[i]) for r in rows)) for i in range(len(headers))]

        def fmt_row(cols: list[str]) -> str:
            return "| " + " | ".join(c.ljust(widths[i]) for i, c in enumerate(cols)) + " |"

        print(fmt_row(headers))
        print("|-" + "-|-".join("-" * w for w in widths) + "-|")
        for r in rows:
            print(fmt_row(r))
    finally:
        if temp_ctx is not None:
            temp_ctx.cleanup()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
