"""覆盖升级前拒绝、配置保留及失败回退。"""
from argparse import Namespace
from contextlib import nullcontext, redirect_stdout
import copy
import io
import json
from pathlib import Path
import shlex
import tempfile
import unittest
from unittest.mock import patch

import upgrade_release as upgrade


class UpgradeTests(unittest.TestCase):
    # setUp 只使用演练配置与无效凭据占位。
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.root = Path(work.name).resolve()
        self.images = {key: f"registry.example/stacknest-{key}@sha256:" + char * 64
                       for key, char in zip(("app", "web", "migrate"), "abc")}
        self.old = {"name": "stacknest", "volumes": {"postgres-data": {}, "stacknest-data": {}, "runner-control": {}},
                    "services": {name: {"image": "old-" + name}
                                 for name in ("stacknest", "runner", "nginx", "migrate", "postgres")}}
        self.old["services"]["nginx"]["ports"] = [{"host_ip": "127.0.0.1", "published": "18080", "target": 82}]
        self.manifest = {"version": "v1.0.0-rc.17", "images": self.images, "sources": {"server": {"commit": "a" * 40}}}

    # test_check_candidate_preserves_baseline 候选校验后仍能发现原配置是否并发变化。
    def test_check_candidate_preserves_baseline(self):
        initial = copy.deepcopy(self.old)
        candidate = json.loads(upgrade.updated_config(self.old, self.images))
        upgrade.ensure_candidate(self.old, candidate, self.images)
        self.assertEqual(self.old, initial)
        candidate["services"]["nginx"]["ports"][0]["host_ip"] = "0.0.0.0"
        with self.assertRaisesRegex(ValueError, "beyond the release images"):
            upgrade.ensure_candidate(self.old, candidate, self.images)

    # test_updated_env_keeps_credentials 镜像替换保留原项目的秘密、覆盖及美元符号。
    def test_updated_env_keeps_credentials(self):
        old = "COMPOSE_FILE=compose.release.yaml:compose.ssh.yaml\r\nSTACKNEST_AUTH_SECRET='x$y'\r\nSTACKNEST_RELEASE=v1.0.0-rc.16\r\n"
        next = upgrade.updated_env(old, self.manifest)
        self.assertIn("STACKNEST_AUTH_SECRET='x$y'\r\n", next)
        self.assertIn("COMPOSE_FILE=compose.release.yaml:compose.ssh.yaml\r\n", next)
        self.assertIn("STACKNEST_RELEASE=v1.0.0-rc.17\r\n", next)
        self.assertNotIn("\n", next.replace("\r\n", ""))
        self.assertIn(self.images["app"], next)
        with self.assertRaisesRegex(ValueError, "duplicate"):
            upgrade.updated_env(old + "STACKNEST_RELEASE=v1.0.0-rc.16\n", self.manifest)

    # test_migrations_gate 迁移内容不同或当前未同步时，禁止切换。
    def test_migrations_gate(self):
        self.old["services"]["migrate"]["command"] = upgrade.MIGRATION_COMMAND + ["test-only"]
        self.old["services"]["stacknest"]["environment"] = {"STACKNEST_DATABASE_URL": "test-only"}
        with patch.object(upgrade, "migration_checksum", side_effect=[b"old", b"new"]), patch.object(upgrade, "run") as run:
            with self.assertRaisesRegex(ValueError, "migration files differ"):
                upgrade.check_migrations([], self.old, self.images["migrate"])
            run.assert_not_called()
        with patch.object(upgrade, "migration_checksum", return_value=b"same"), patch.object(upgrade, "run", side_effect=[b"", b"PENDING 1"]):
            with self.assertRaisesRegex(ValueError, "pending or incomplete"):
                upgrade.check_migrations([], self.old, self.images["migrate"])

    # test_preflight_summary 失败步骤保留状态，重试命令完整保留部署路径和 --check。
    def test_preflight_summary(self):
        args = Namespace(release=self.root / "new release", compose=self.root / "private settings.json",
                         env_file=None, backup_root=self.root / "backups & files", project="stacknest",
                         backup_compose=None, backup_timer="stacknest-backup.timer", check=True)
        results = {}
        with upgrade.preflight_step(results, "发布包"):
            pass
        with self.assertRaisesRegex(RuntimeError, "migration failure"):
            with upgrade.preflight_step(results, "数据库迁移"):
                raise RuntimeError("migration failure")
        output = io.StringIO()
        with redirect_stdout(output):
            upgrade.print_preflight(args, {"current": "v1.0.1", "target": "v1.0.2"}, results)
        summary = output.getvalue()
        self.assertIn("v1.0.1 → v1.0.2", summary)
        self.assertIn("发布包 · 通过", summary)
        self.assertIn("数据库迁移 · 失败", summary)
        self.assertIn("入口 · 未执行", summary)
        command = shlex.split(summary.split("处理后重跑 ", 1)[1].strip())
        self.assertEqual(command[3:], [
            str(args.release), "--compose", str(args.compose), "--backup-root", str(args.backup_root),
            "--project", args.project, "--backup-timer", args.backup_timer, "--check",
        ])

    # test_entries_follow_published_ports 使用实际入口和域名，有 TLS 时跳过 HTTP 跳转端口。
    def test_entries_follow_published_ports(self):
        service = self.old["services"]["nginx"]
        service["environment"] = {"STACKNEST_ADMIN_DOMAIN": "stack.example.com"}
        service["ports"] = [{"target": target} for target in (80, 81, 82, 443)]
        ports = {
            "80/tcp": [{"HostIp": "0.0.0.0", "HostPort": "80"}],
            "81/tcp": [{"HostIp": "127.0.0.1", "HostPort": "18081"}],
            "82/tcp": [{"HostIp": "127.0.0.1", "HostPort": "18080"}],
            "443/tcp": [{"HostIp": "0.0.0.0", "HostPort": "10443"}, {"HostIp": "::", "HostPort": "10443"}],
        }
        with patch.object(upgrade, "run", side_effect=[b"container", json.dumps(ports).encode()]):
            self.assertEqual(upgrade.nginx_entries([], self.old), [
                ("HTTPS", "127.0.0.1", 10443, "stack.example.com"),
                ("HTTPS", "::1", 10443, "stack.example.com"),
                ("Tunnel", "127.0.0.1", 18081, "stack.example.com"),
                ("SSH", "127.0.0.1", 18080, "localhost"),
            ])

    # test_entry_rejects_wrong_route 防止静态项目或 SPA 回退页面掩盖 API 入口错误。
    def test_entry_rejects_wrong_route(self):
        home = (200, "text/html", b"<title>StackNest</title>")
        with patch.object(upgrade, "nginx_entries", return_value=[("SSH", "127.0.0.1", 18080, "localhost")]):
            with patch.object(upgrade, "entry_response", side_effect=[home, home]):
                with self.assertRaisesRegex(RuntimeError, "API health"):
                    upgrade.check_entry([], self.old)
            with patch.object(upgrade, "entry_response", side_effect=[home, (503, "application/json", b'{"status":"unavailable"}')]):
                with self.assertRaisesRegex(RuntimeError, "HTTP 503"):
                    upgrade.check_entry([], self.old)
            with patch.object(upgrade, "entry_response", side_effect=[home, (200, "application/json", b'{"status":"ok"}')]), \
                    patch("sys.stdout", new_callable=io.StringIO) as output:
                upgrade.check_entry([], self.old)
                self.assertIn("entry=verified", output.getvalue())

    # test_smtp_warns_without_hiding_runtime_failure 只有 SMTP 故障时继续，运行依赖失败仍报错。
    def test_smtp_warns_without_hiding_runtime_failure(self):
        smtp = {"name": "smtp", "status": "fail"}
        running = json.dumps({"version": "v1.0.0-rc.17", "revision": "a" * 40}).encode()
        with patch.object(upgrade, "read_config", return_value=self.old), \
                patch.object(upgrade, "check_entry") as entry, patch("sys.stdout", new_callable=io.StringIO) as output:
            report = json.dumps({"checks": [smtp], "failed": True}).encode()
            with patch.object(upgrade, "run", side_effect=[running, b"", report]):
                self.assertEqual(upgrade.check_health([], "v1.0.0-rc.17"), "a" * 40)
            self.assertIn("warning=SMTP", output.getvalue())
            entry.assert_called_once_with([], self.old)
            report = json.dumps({"checks": [smtp, {"name": "docker", "status": "fail"}], "failed": True}).encode()
            with patch.object(upgrade, "run", side_effect=[running, b"", report]):
                with self.assertRaisesRegex(RuntimeError, "diagnostics failed: docker"):
                    upgrade.check_health([], "v1.0.0-rc.17")

    # test_retention_only_removes_recorded_older_images 只有本实例拉取、启用且无其他引用的更早镜像会被回收。
    def test_retention_only_removes_recorded_older_images(self):
        refs = [f"ghcr.io/test/stacknest-app@sha256:{i:064x}" for i in range(12)]
        ids = [f"sha256:{i+100:064x}" for i in range(12)]
        current = {"services": {name: {"image": refs[1]} for name in upgrade.COMPONENTS}}
        target = {"app": refs[0]}
        removed = []

        # details 模拟被改标签、多摘要或已更换编号的镜像。
        def details(ref):
            i = refs.index(ref)
            return (ids[11] if i == 6 else ids[i], ["local:v1"] if i == 4 else [],
                    [ref, refs[11]] if i == 5 else [ref])

        # fake 记录删除参数，模拟停止容器和被 Docker 拒绝的删除。
        def fake(cmd, *args):
            if cmd[1] == "ps":
                return b"stopped" if cmd[-1] == "ancestor=" + ids[3] else b""
            if cmd[1:3] == ["image", "rm"]:
                self.assertEqual(cmd[3:-1], ["--no-prune"])
                if cmd[-1] == ids[9]:
                    raise RuntimeError("busy")
                removed.append(cmd[-1])
            if cmd[1:3] == ["image", "ls"]:
                return ids[8].encode()
            return b""

        with patch.object(upgrade, "run", side_effect=fake), patch.object(upgrade, "image_details", side_effect=details):
            folder = upgrade.upgrade_folder(self.root)
            for i in (0, 1, 2, 3, 7, 8, 9):
                upgrade.pull_release_image(self.root, "stacknest", "app", refs[i])
            self.assertFalse((folder / f"pull-stacknest.{ids[8][7:]}.json").exists())
            for i in (2, 3, 4, 5, 6, 9, 10):
                project = "other" if i == 10 else "stacknest"
                path = folder / f"pull-{project}.{ids[i][7:]}.json"
                path.write_text(json.dumps({"ref": refs[i], "active": True}))
            upgrade.retire_release_images(folder, "stacknest", current, target)
            self.assertEqual(removed, [ids[2]])
            for i in (0, 1, 7, 9):
                data = json.loads((folder / f"pull-stacknest.{ids[i][7:]}.json").read_bytes())
                self.assertEqual(data["active"], i != 7)

    # test_rollback_restores_every_file 验收失败后按原配置重启，连同备份与公网快照一并恢复。
    def test_rollback_restores_every_file(self):
        files = {self.root / name: (("old " + name + "\r\n").encode(), "new " + name)
                 for name in ("compose.json", "compose.public.json", "compose.resolved.json")}
        for path, (original, _) in files.items():
            path.write_bytes(original)
        calls = []

        # start 记录每次启动读取的文件内容。
        def start(_command):
            calls.append({path.name: path.read_bytes() for path in files})

        with patch.object(upgrade, "backup_lock", return_value=nullcontext(None)), \
                patch.object(upgrade, "read_config", return_value=self.old), \
                patch.object(upgrade, "check_idle"), patch.object(upgrade, "backup") as backup, \
                patch.object(upgrade, "run"), patch.object(upgrade, "start", side_effect=start), \
                patch.object(upgrade, "check_health", side_effect=[RuntimeError("fixture failed"), "old"]), \
                patch("sys.stdout", new_callable=io.StringIO):
            with self.assertRaisesRegex(RuntimeError, "fixture failed"):
                upgrade.apply_release(self.root, [], "stacknest", self.old, files, "v1.0.0-rc.16",
                                      self.manifest, self.root, self.root / "status", None)
            backup.assert_called_once()
        self.assertEqual(calls, [{path.name: content.encode() for path, (_, content) in files.items()},
                                 {path.name: original for path, (original, _) in files.items()}])

    # test_failed_backup_recovers_original 备份失败时恢复服务和被冻结的应用，保留原配置。
    def test_failed_backup_recovers_original(self):
        path = self.root / "compose.json"
        path.write_text("original", encoding="utf-8")
        with patch.object(upgrade, "backup_lock", return_value=nullcontext(None)), \
                patch.object(upgrade, "read_config", return_value=self.old), \
                patch.object(upgrade, "check_idle"), \
                patch.object(upgrade, "backup", side_effect=RuntimeError("fixture backup failed")), \
                patch.object(upgrade, "run") as run, patch.object(upgrade, "start") as start, \
                patch.object(upgrade, "check_health") as health, patch("sys.stdout", new_callable=io.StringIO):
            with self.assertRaisesRegex(RuntimeError, "fixture backup failed"):
                upgrade.apply_release(self.root, [], "stacknest", self.old, {path: (b"original", "updated")}, "v1.0.0-rc.16",
                                      self.manifest, self.root, self.root / "status", None)
            start.assert_called_once_with([])
            self.assertIn("apps-thaw", run.call_args.args[0])
            health.assert_called_once_with([], "v1.0.0-rc.16")
        self.assertEqual(path.read_text(encoding="utf-8"), "original")

    # test_backup_keeps_operator_edits 运维在备份期间修改配置时，保留原服务和对方修改。
    def test_backup_keeps_operator_edits(self):
        path = self.root / "compose.json"
        path.write_bytes(b"original")

        # edit 模拟在备份完成时，有人写入了不同的配置。
        def edit(*_args):
            path.write_bytes(b"operator edit")

        with patch.object(upgrade, "backup_lock", return_value=nullcontext(None)), \
                patch.object(upgrade, "read_config", return_value=self.old), \
                patch.object(upgrade, "check_idle"), patch.object(upgrade, "backup", side_effect=edit), \
                patch.object(upgrade, "run") as run, patch("sys.stdout", new_callable=io.StringIO):
            with self.assertRaisesRegex(ValueError, "deployment files changed"):
                upgrade.apply_release(self.root, [], "stacknest", self.old, {path: (b"original", "updated")}, "v1.0.0-rc.16",
                                      self.manifest, self.root, self.root / "status", None)
            run.assert_not_called()
        self.assertEqual(path.read_bytes(), b"operator edit")


if __name__ == "__main__":
    unittest.main()
