"""Unit tests for scripts/dev-deploy using synthetic fixtures and mocked SSH."""

from __future__ import annotations

import gzip
import io
import os
import shlex
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import types
import unittest
from contextlib import redirect_stdout
from pathlib import Path
from unittest import mock

REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPT_PATH = REPO_ROOT / "scripts" / "dev-deploy"


def extract_python_source(script_path: Path) -> str:
    text = script_path.read_text(encoding="utf-8")
    marker = "exec python3 - \"$@\" <<'EOF'\n"
    start = text.index(marker) + len(marker)
    end = text.rindex("\nEOF")
    return text[start:end]


def load_dev_deploy_module() -> types.ModuleType:
    mod_name = "dev_deploy_mod"
    mod = types.ModuleType(mod_name)
    mod.__file__ = str(SCRIPT_PATH)
    sys.modules[mod_name] = mod
    src = extract_python_source(SCRIPT_PATH)
    exec(compile(src, str(SCRIPT_PATH), "exec"), mod.__dict__)
    return mod


dd = load_dev_deploy_module()


def make_fake_binary(path: Path, version_text: str) -> Path:
    path.write_text(
        f"#!/bin/sh\nif [ \"${{1:-}}\" = \"--version\" ]; then\n  printf '%s\\n' {shlex.quote(version_text)}\nfi\n",
        encoding="utf-8",
    )
    path.chmod(0o755)
    return path


class TestDevDeploy(unittest.TestCase):
    def test_dry_run_synthetic_config(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            cfg = Path(tmp) / "machines.toml"
            cfg.write_text(
                '[machines.ex-mac]\n'
                'host = "local"\n'
                'os = "darwin"\n'
                'arch = "arm64"\n'
                'bin_dir = "~/.local/bin"\n'
                'restart = "none"\n\n'
                '[machines.ex-linux]\n'
                'host = "deploy@example.invalid"\n'
                'os = "linux"\n'
                'arch = "amd64"\n'
                'bin_dir = "~/bin"\n'
                'restart = "systemd"\n'
                'service = "example.service"\n',
                encoding="utf-8",
            )
            res = subprocess.run(
                [str(SCRIPT_PATH), "--config", str(cfg), "--dry-run", "--force"],
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            self.assertIn("tool=agent-coord", res.stdout)
            self.assertIn("force=True", res.stdout)
            self.assertIn("ex-mac: host=local target=darwin/arm64", res.stdout)
            self.assertIn("ex-linux: host=deploy@example.invalid target=linux/amd64", res.stdout)

    def test_remote_script_quotes_service_and_paths(self) -> None:
        spec = dd.ToolSpec(name="agent-coord", bins=(("agent-coord", "."),), version_pkg="main")
        tricky_svc = "svc; echo pwned 'quote'"

        linux_m = dd.Machine(
            name="ex-linux",
            host="deploy@example.invalid",
            goos="linux",
            goarch="amd64",
            bin_dir="~/my bin",
            restart="systemd",
            service=tricky_svc,
        )
        script = dd.build_remote_script(linux_m, spec, {"agent-coord": "a" * 64}, force=False)
        self.assertIn(f"systemctl --user restart {shlex.quote(tricky_svc)}", script)
        self.assertIn('dir="$HOME"/\'my bin\'', script)
        self.assertIn("DEV_DEPLOY_SKIP", script)
        self.assertIn("DEV_DEPLOY_NEED", script)
        self.assertIn("DEV_DEPLOY_READY", script)
        self.assertIn("gzip -dc", script)
        self.assertIn("DEV_DEPLOY_VER_START", script)

        mac_m = dd.Machine(
            name="ex-mac",
            host="deploy@example.invalid",
            goos="darwin",
            goarch="arm64",
            bin_dir="~/.local/bin",
            restart="launchd",
            service=tricky_svc,
        )
        mac_script = dd.build_remote_script(mac_m, spec, {"agent-coord": "b" * 64}, force=True)
        self.assertIn(f'launchctl kickstart -k "gui/$(id -u)/"{shlex.quote(tricky_svc)}', mac_script)
        self.assertNotIn("DEV_DEPLOY_SKIP", mac_script)
        self.assertIn("gzip -dc", mac_script)

    def test_deploy_remote_single_ssh_gzip_sha256_skip_and_force(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            remote_home = tmp_path / "remote-home"
            remote_home.mkdir()
            src_v1 = make_fake_binary(tmp_path / "demo-v1", "demo v1.0.0")
            art_v1 = dd.prepare_artifact(src_v1, compress=True)
            self.assertIsNotNone(art_v1.gz_path)
            with art_v1.gz_path.open("rb") as fh:
                self.assertEqual(gzip.decompress(fh.read()), src_v1.read_bytes())

            spec = dd.ToolSpec(name="demo", bins=(("demo", "."),), version_pkg="main")
            machine = dd.Machine(
                name="ex-remote",
                host="deploy@example.invalid",
                goos="linux",
                goarch="amd64",
                bin_dir="~/.local/bin",
                restart="none",
                service="",
            )

            ssh_calls: list[tuple[list[str], int]] = []
            real_popen = subprocess.Popen

            def fake_popen(cmd: list[str], **kwargs: object) -> subprocess.Popen[bytes]:
                self.assertEqual(cmd[0], "ssh")
                self.assertEqual(cmd[-2], "deploy@example.invalid")
                remote_sh = cmd[-1]
                env = os.environ.copy()
                env["HOME"] = str(remote_home)
                proc = real_popen(["/bin/sh", "-c", remote_sh], env=env, **kwargs)  # type: ignore[arg-type]

                orig_stdin = proc.stdin
                written_bytes = [0]
                closed = [False]

                class CountingWriter:
                    def write(self, data: bytes) -> int:
                        written_bytes[0] += len(data)
                        assert orig_stdin is not None
                        return orig_stdin.write(data)

                    def flush(self) -> None:
                        assert orig_stdin is not None
                        if not closed[0]:
                            orig_stdin.flush()

                    def close(self) -> None:
                        assert orig_stdin is not None
                        if not closed[0]:
                            closed[0] = True
                            orig_stdin.close()
                            ssh_calls.append((cmd, written_bytes[0]))

                proc.stdin = CountingWriter()  # type: ignore[assignment]
                return proc

            with mock.patch.object(dd.subprocess, "Popen", side_effect=fake_popen):
                # 1. Initial upload: gzip -1 streamed over 1 SSH call
                out1 = dd.deploy_remote(machine, spec, {"demo": art_v1}, force=False)
                self.assertEqual(len(ssh_calls), 1)
                self.assertEqual(ssh_calls[0][1], art_v1.gz_size)
                self.assertTrue(any("installed ~/.local/bin/demo" in line for line in out1))
                self.assertIn("  version: demo v1.0.0", out1)

                # 2. Second deploy with identical binary: sha256 match skips upload (0 bytes)
                out2 = dd.deploy_remote(machine, spec, {"demo": art_v1}, force=False)
                self.assertEqual(len(ssh_calls), 2)
                self.assertEqual(ssh_calls[1][1], 0)
                self.assertTrue(any("skipped ~/.local/bin/demo (sha256 match)" in line for line in out2))
                self.assertIn("  version: demo v1.0.0", out2)

                # 3. --force uploads even when sha256 matches
                out3 = dd.deploy_remote(machine, spec, {"demo": art_v1}, force=True)
                self.assertEqual(len(ssh_calls), 3)
                self.assertEqual(ssh_calls[2][1], art_v1.gz_size)
                self.assertTrue(any("installed ~/.local/bin/demo" in line for line in out3))
                self.assertIn("  version: demo v1.0.0", out3)

    def test_deploy_remote_multi_bin_partial_skip(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            remote_home = tmp_path / "remote-home"
            remote_home.mkdir()
            a1 = dd.prepare_artifact(make_fake_binary(tmp_path / "bin-a", "bin-a 1.0"), compress=True)
            b1 = dd.prepare_artifact(make_fake_binary(tmp_path / "bin-b", "bin-b 1.0"), compress=True)
            b2 = dd.prepare_artifact(make_fake_binary(tmp_path / "bin-b-new", "bin-b 2.0"), compress=True)

            spec = dd.ToolSpec(name="multi", bins=(("bin-a", "."), ("bin-b", ".")), version_pkg="main")
            machine = dd.Machine(
                name="ex-multi",
                host="deploy@example.invalid",
                goos="linux",
                goarch="amd64",
                bin_dir="~/.local/bin",
                restart="none",
                service="",
            )
            real_popen = subprocess.Popen

            def fake_popen(cmd: list[str], **kwargs: object) -> subprocess.Popen[bytes]:
                env = os.environ.copy()
                env["HOME"] = str(remote_home)
                return real_popen(["/bin/sh", "-c", cmd[-1]], env=env, **kwargs)  # type: ignore[arg-type]

            with mock.patch.object(dd.subprocess, "Popen", side_effect=fake_popen):
                out1 = dd.deploy_remote(machine, spec, {"bin-a": a1, "bin-b": b1}, force=False)
                self.assertTrue(any("installed ~/.local/bin/bin-a" in line for line in out1))
                self.assertTrue(any("installed ~/.local/bin/bin-b" in line for line in out1))
                self.assertIn("  version: bin-a 1.0", out1)
                self.assertIn("  version: bin-b 1.0", out1)

                out2 = dd.deploy_remote(machine, spec, {"bin-a": a1, "bin-b": b2}, force=False)
                self.assertTrue(any("skipped ~/.local/bin/bin-a (sha256 match)" in line for line in out2))
                self.assertTrue(any("installed ~/.local/bin/bin-b" in line for line in out2))
                self.assertIn("  version: bin-a 1.0", out2)
                self.assertIn("  version: bin-b 2.0", out2)

    def test_deploy_local_skip_and_force(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            dest = tmp_path / "bin"
            src = make_fake_binary(tmp_path / "local-bin", "local-bin 1.2.3")
            art = dd.prepare_artifact(src, compress=False)
            self.assertIsNone(art.gz_path)

            spec = dd.ToolSpec(name="local-bin", bins=(("local-bin", "."),), version_pkg="main")
            machine = dd.Machine(
                name="ex-local",
                host="local",
                goos="darwin",
                goarch="arm64",
                bin_dir=str(dest),
                restart="none",
                service="",
            )

            out1 = dd.deploy_local(machine, spec, {"local-bin": art}, force=False)
            self.assertTrue(any("installed" in line for line in out1))
            self.assertIn("  version: local-bin 1.2.3", out1)

            out2 = dd.deploy_local(machine, spec, {"local-bin": art}, force=False)
            self.assertTrue(any("skipped" in line and "sha256 match" in line for line in out2))

            out3 = dd.deploy_local(machine, spec, {"local-bin": art}, force=True)
            self.assertTrue(any("installed" in line for line in out3))

    def test_pipeline_starts_deploy_before_slow_target_finishes(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            spec = dd.ToolSpec(name="pipe", bins=(("pipe", "."),), version_pkg="main")
            meta = dd.GitBuildMeta(branch="main", commit="deadbeef", build_time="2026-01-01T00:00:00Z")
            machines = [
                dd.Machine("fast", "fast@example.invalid", "darwin", "arm64", "~/.local/bin", "none", ""),
                dd.Machine("slow", "slow@example.invalid", "linux", "amd64", "~/.local/bin", "none", ""),
            ]

            slow_gate = threading.Event()
            fast_deployed = threading.Event()
            events: list[str] = []
            lock = threading.Lock()

            def fake_build(
                root: Path,
                sp: dd.ToolSpec,
                goos: str,
                goarch: str,
                bin_name: str,
                pkg: str,
                ldflags: str,
                out_dir: Path,
                compress: bool,
            ) -> dd.BuiltArtifact:
                if goos == "linux":
                    self.assertTrue(fast_deployed.wait(timeout=5.0), "fast machine did not deploy while slow build waited")
                    slow_gate.wait(timeout=5.0)
                art_path = make_fake_binary(out_dir / f"{bin_name}-{goos}-{goarch}", f"{goos}/{goarch}")
                return dd.prepare_artifact(art_path, compress=compress)

            def fake_deploy_remote(
                machine: dd.Machine,
                sp: dd.ToolSpec,
                artifacts: dict[str, dd.BuiltArtifact],
                force: bool = False,
            ) -> list[str]:
                with lock:
                    events.append(f"deploy:{machine.name}")
                if machine.name == "fast":
                    fast_deployed.set()
                    slow_gate.set()
                return [f"  installed {machine.bin_dir}/pipe", f"  version: {machine.goos}/{machine.goarch}"]

            with (
                mock.patch.object(dd, "build_one_target", side_effect=fake_build),
                mock.patch.object(dd, "deploy_remote", side_effect=fake_deploy_remote),
                redirect_stdout(io.StringIO()),
            ):
                results, errors = dd.pipeline_build_and_deploy(tmp_path, spec, machines, meta, tmp_path, force=False)

            self.assertEqual(errors, {})
            self.assertEqual(set(results.keys()), {"fast", "slow"})
            self.assertEqual(events[0], "deploy:fast")

    def test_remote_windows_rejected(self) -> None:
        spec = dd.ToolSpec(name="demo", bins=(("demo", "."),), version_pkg="main")
        machine = dd.Machine("win", "win@example.invalid", "windows", "amd64", "~/bin", "none", "")
        with tempfile.TemporaryDirectory() as tmp:
            art = dd.prepare_artifact(make_fake_binary(Path(tmp) / "demo.exe", "1.0"), compress=True)
            with self.assertRaises(RuntimeError):
                dd.deploy_remote(machine, spec, {"demo": art}, force=False)

    def test_deploy_remote_multi_bin_corrupt_gzip_fails_without_replacing(self) -> None:
        spec = dd.ToolSpec(name="multi", bins=(("bin-a", "."), ("bin-b", ".")), version_pkg="main")
        machine = dd.Machine(
            name="ex-multi",
            host="deploy@example.invalid",
            goos="linux",
            goarch="amd64",
            bin_dir="~/.local/bin",
            restart="none",
            service="",
        )
        script = dd.build_remote_script(machine, spec, {"bin-a": "a" * 64, "bin-b": "b" * 64}, force=False)
        self.assertNotIn("gzip -dc | tar", script)
        self.assertIn('gzip -dc > "$tmp_dir/payload.tar"', script)
        self.assertIn('tar -xf "$tmp_dir/payload.tar" -C "$tmp_dir"', script)

        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            remote_home = tmp_path / "remote-home"
            bin_dir = remote_home / ".local" / "bin"
            bin_dir.mkdir(parents=True)
            existing_a = make_fake_binary(bin_dir / "bin-a", "bin-a orig")
            existing_b = make_fake_binary(bin_dir / "bin-b", "bin-b orig")
            orig_a_bytes = existing_a.read_bytes()
            orig_b_bytes = existing_b.read_bytes()

            new_a = dd.prepare_artifact(make_fake_binary(tmp_path / "bin-a", "bin-a new"), compress=True)
            new_b = dd.prepare_artifact(make_fake_binary(tmp_path / "bin-b", "bin-b new"), compress=True)
            valid_tgz = dd.build_tar_gz_bytes([("bin-a", new_a), ("bin-b", new_b)])
            # Corrupt the gzip CRC/ISIZE trailer after a complete tar stream.
            corrupt_tgz = valid_tgz[:-4] + bytes([valid_tgz[-4] ^ 0xFF]) + valid_tgz[-3:]

            real_popen = subprocess.Popen

            def fake_popen(cmd: list[str], **kwargs: object) -> subprocess.Popen[bytes]:
                env = os.environ.copy()
                env["HOME"] = str(remote_home)
                return real_popen(["/bin/sh", "-c", cmd[-1]], env=env, **kwargs)  # type: ignore[arg-type]

            with (
                mock.patch.object(dd.subprocess, "Popen", side_effect=fake_popen),
                mock.patch.object(dd, "build_tar_gz_bytes", return_value=corrupt_tgz),
            ):
                with self.assertRaises(RuntimeError):
                    dd.deploy_remote(machine, spec, {"bin-a": new_a, "bin-b": new_b}, force=False)

            self.assertEqual(existing_a.read_bytes(), orig_a_bytes)
            self.assertEqual(existing_b.read_bytes(), orig_b_bytes)
            leftover = [p.name for p in bin_dir.iterdir() if p.name.startswith(".dev-deploy.")]
            self.assertEqual(leftover, [])

    def test_git_meta_reproducible_clean_dirty_and_source_date_epoch(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp) / "repo"
            repo.mkdir()
            git_env = {
                **os.environ,
                "GIT_AUTHOR_NAME": "Test User",
                "GIT_AUTHOR_EMAIL": "test@example.invalid",
                "GIT_COMMITTER_NAME": "Test User",
                "GIT_COMMITTER_EMAIL": "test@example.invalid",
                "GIT_AUTHOR_DATE": "2026-01-02T03:04:05Z",
                "GIT_COMMITTER_DATE": "2026-01-02T03:04:05Z",
            }
            git_env.pop("SOURCE_DATE_EPOCH", None)

            def run_git(*args: str) -> None:
                subprocess.run(["git", "-C", str(repo), *args], env=git_env, check=True, capture_output=True)

            run_git("init", "-b", "main")
            src = repo / "hello.txt"
            src.write_text("v1\n", encoding="utf-8")
            run_git("add", "hello.txt")
            run_git("commit", "-m", "init")

            with mock.patch.dict(os.environ, git_env, clear=True):
                m1 = dd.git_meta(repo)
                m2 = dd.git_meta(repo)
            self.assertEqual(m1, m2)
            self.assertEqual(m1.branch, "main")
            self.assertFalse(m1.commit.endswith("-dirty"))
            self.assertIn("2026-01-02T03:04:05", m1.build_time)

            # Dirty tree derives deterministic timestamp from modified/untracked files.
            src.write_text("v2\n", encoding="utf-8")
            os.utime(src, (1700000123, 1700000123))
            with mock.patch.dict(os.environ, git_env, clear=True):
                d1 = dd.git_meta(repo)
                d2 = dd.git_meta(repo)
            self.assertEqual(d1, d2)
            self.assertTrue(d1.commit.endswith("-dirty"))
            self.assertEqual(d1.build_time, "2023-11-14T22:15:23Z")

            # SOURCE_DATE_EPOCH overrides build_time deterministically.
            sde_env = {**git_env, "SOURCE_DATE_EPOCH": "1700000000"}
            with mock.patch.dict(os.environ, sde_env, clear=True):
                s1 = dd.git_meta(repo)
            self.assertEqual(s1.build_time, "2023-11-14T22:13:20Z")

    def test_repeated_builds_of_identical_sources_skip_upload(self) -> None:
        if shutil.which("go") is None:
            self.skipTest("go toolchain not installed")

        go_env_out = subprocess.check_output(["go", "env", "GOOS", "GOARCH"], text=True).split()
        host_goos, host_goarch = go_env_out[0], go_env_out[1]

        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            repo = tmp_path / "repo"
            pkg_dir = repo / "tools" / "demo"
            pkg_dir.mkdir(parents=True)
            (pkg_dir / "go.mod").write_text("module example.invalid/demo\n\ngo 1.21\n", encoding="utf-8")
            (pkg_dir / "main.go").write_text(
                'package main\n'
                'import "fmt"\n'
                'var (buildDev, buildBranch, buildCommit, buildTime string)\n'
                'func main() { fmt.Printf("demo %s %s\\n", buildCommit, buildTime) }\n',
                encoding="utf-8",
            )
            git_env = {
                **os.environ,
                "GIT_AUTHOR_NAME": "Test User",
                "GIT_AUTHOR_EMAIL": "test@example.invalid",
                "GIT_COMMITTER_NAME": "Test User",
                "GIT_COMMITTER_EMAIL": "test@example.invalid",
                "GIT_AUTHOR_DATE": "2026-01-02T03:04:05Z",
                "GIT_COMMITTER_DATE": "2026-01-02T03:04:05Z",
            }
            git_env.pop("SOURCE_DATE_EPOCH", None)
            subprocess.run(["git", "-C", str(repo), "init", "-b", "main"], env=git_env, check=True, capture_output=True)
            subprocess.run(["git", "-C", str(repo), "add", "."], env=git_env, check=True, capture_output=True)
            subprocess.run(["git", "-C", str(repo), "commit", "-m", "init"], env=git_env, check=True, capture_output=True)

            spec = dd.ToolSpec(name="demo", bins=(("demo", "."),), version_pkg="main")
            out1_dir = tmp_path / "build1"
            out2_dir = tmp_path / "build2"
            out1_dir.mkdir()
            out2_dir.mkdir()

            with mock.patch.dict(os.environ, git_env, clear=True):
                meta1 = dd.git_meta(repo)
                art1 = dd.build_one_target(
                    repo,
                    spec,
                    host_goos,
                    host_goarch,
                    "demo",
                    ".",
                    dd.build_ldflags(spec, meta1),
                    out1_dir,
                    compress=True,
                )
                meta2 = dd.git_meta(repo)
                art2 = dd.build_one_target(
                    repo,
                    spec,
                    host_goos,
                    host_goarch,
                    "demo",
                    ".",
                    dd.build_ldflags(spec, meta2),
                    out2_dir,
                    compress=True,
                )

            self.assertEqual(meta1, meta2)
            self.assertEqual(art1.sha256, art2.sha256)

            remote_home = tmp_path / "remote-home"
            remote_home.mkdir()
            machine = dd.Machine(
                name="ex-repro",
                host="deploy@example.invalid",
                goos=host_goos,
                goarch=host_goarch,
                bin_dir="~/.local/bin",
                restart="none",
                service="",
            )

            uploaded_bytes: list[int] = []
            real_popen = subprocess.Popen

            def fake_popen(cmd: list[str], **kwargs: object) -> subprocess.Popen[bytes]:
                env = os.environ.copy()
                env["HOME"] = str(remote_home)
                proc = real_popen(["/bin/sh", "-c", cmd[-1]], env=env, **kwargs)  # type: ignore[arg-type]
                orig_stdin = proc.stdin
                written = [0]
                closed = [False]

                class CountingWriter:
                    def write(self, data: bytes) -> int:
                        written[0] += len(data)
                        assert orig_stdin is not None
                        return orig_stdin.write(data)

                    def flush(self) -> None:
                        assert orig_stdin is not None
                        if not closed[0]:
                            orig_stdin.flush()

                    def close(self) -> None:
                        assert orig_stdin is not None
                        if not closed[0]:
                            closed[0] = True
                            orig_stdin.close()
                            uploaded_bytes.append(written[0])

                proc.stdin = CountingWriter()  # type: ignore[assignment]
                return proc

            with mock.patch.object(dd.subprocess, "Popen", side_effect=fake_popen):
                res1 = dd.deploy_remote(machine, spec, {"demo": art1}, force=False)
                res2 = dd.deploy_remote(machine, spec, {"demo": art2}, force=False)

            self.assertEqual(uploaded_bytes, [art1.gz_size, 0])
            self.assertTrue(any("installed ~/.local/bin/demo" in line for line in res1))
            self.assertTrue(any("skipped ~/.local/bin/demo (sha256 match)" in line for line in res2))

    def test_release_aliases_loaded_and_linked(self) -> None:
        spec = dd.load_tool_spec(REPO_ROOT, "agent-meter")
        self.assertEqual(spec.bins, (("agent-meter", "cmd/agent-meter"),))
        self.assertEqual(spec.aliases, (("agent-quota", "agent-meter"), ("agent-top", "agent-meter")))

        with tempfile.TemporaryDirectory() as tmp:
            tmp_path = Path(tmp)
            dest = tmp_path / "bin"
            raw = make_fake_binary(tmp_path / "agent-meter", "agent-meter dev")
            art = dd.prepare_artifact(raw, compress=False)
            machine = dd.Machine(
                name="local-mac",
                host="local",
                goos="darwin",
                goarch="arm64",
                bin_dir=str(dest),
                restart="none",
                service="",
            )
            lines = dd.deploy_local(machine, spec, {"agent-meter": art}, force=False)
            self.assertTrue(any("aliased" in line and "agent-quota" in line for line in lines))
            self.assertEqual(os.readlink(dest / "agent-quota"), "agent-meter")
            self.assertEqual(os.readlink(dest / "agent-top"), "agent-meter")

            remote_m = dd.Machine(
                name="ex-linux",
                host="deploy@example.invalid",
                goos="linux",
                goarch="arm64",
                bin_dir="~/.local/bin",
                restart="none",
                service="",
            )
            script = dd.build_remote_script(remote_m, spec, {"agent-meter": art.sha256}, force=False)
            self.assertIn('ln -sfn agent-meter "$dir"/agent-quota', script)
            self.assertIn('ln -sfn agent-meter "$dir"/agent-top', script)


if __name__ == "__main__":
    unittest.main()
