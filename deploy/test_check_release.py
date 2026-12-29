"""验证隔离发布回归的完成条件和清理范围，不连接 Docker。"""

import hashlib
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import check_release


class DockerReleaseTests(unittest.TestCase):
    def test_cookie_only_or_static_only_cannot_pass(self):
        """前端版本不配套时静态站点成功也不能放行。"""
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            config = root / "web/scripts/release.config.ts"
            config.parent.mkdir(parents=True)
            config.touch()
            with patch("check_release.shutil.which", return_value="pnpm"), \
                    patch("check_release.run", return_value="") as run:
                with self.assertRaisesRegex(RuntimeError, "Docker lifecycle"):
                    check_release.browser_check(root / "server", root, 5000, 5001, {})
                self.assertEqual(run.call_args.args[1]["STACKNEST_SMOKE_APP_DIR"], str(root))
                (root / "docker-lifecycle.ok").write_text("ok\n", encoding="utf-8")
                check_release.browser_check(root / "server", root, 5000, 5001, {})

    def test_cleanup_is_scoped_and_continues_after_error(self):
        """一次清理失败也应继续回收其余夹具并最终报错。"""
        project = "stacknest-release-check-0123456789ab"
        instance = hashlib.sha256((project + "_stacknest-data").encode()).hexdigest()[:12]
        owner = "label=io.stacknest.instance=" + instance
        image = "label=io.stacknest.release-smoke=" + project
        with patch("check_release.run", side_effect=[
            "fixture1\n", RuntimeError("fixture"), "", "fixture2\nfixture2\n", "",
        ]) as run:
            with self.assertRaisesRegex(RuntimeError, "container"):
                check_release.cleanup_app_resources(project, {})
        commands = [call.args[0] for call in run.call_args_list]
        self.assertEqual([cmd[cmd.index("--filter") + 1] for cmd in commands if cmd[2] == "ls"],
                         [owner, owner, image])
        self.assertEqual([cmd for cmd in commands if cmd[2] == "rm"], [
            ["docker", "container", "rm", "-f", "-v", "fixture1"],
            ["docker", "image", "rm", "--no-prune", "fixture2"],
        ])
