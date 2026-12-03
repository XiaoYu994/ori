from pathlib import Path
import subprocess
import tempfile
import unittest

try:
    import yaml  # type: ignore[import-untyped]
except ImportError:
    yaml = None

_REPO_ROOT = Path(__file__).resolve().parents[2]
_RENDER_SCRIPT = _REPO_ROOT / "deploy" / "alertmanager" / "render-config.sh"
_ALERTS_FILE = _REPO_ROOT / "deploy" / "alerts.yml"


class RenderConfigTest(unittest.TestCase):
    def test_render_feishu_only_and_dual_channel_configs(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_dir = Path(tmp)
            feishu_yml = tmp_dir / "am-feishu.yml"
            dual_yml = tmp_dir / "am-dual.yml"
            pass_file = tmp_dir / "smtp.pass"

            subprocess.run(
                [str(_RENDER_SCRIPT), "--render-only", str(feishu_yml)],
                check=True,
                capture_output=True,
                text=True,
                env={"PATH": "/usr/local/bin:/usr/bin:/bin"},
            )
            feishu_text = feishu_yml.read_text(encoding="utf-8")
            self.assertNotIn("email_configs:", feishu_text)

            env_dual = {
                "PATH": "/usr/local/bin:/usr/bin:/bin",
                "ALERT_SMTP_SMARTHOST": "smtp.example.com:465",
                "ALERT_SMTP_FROM": "alert@example.com",
                "ALERT_SMTP_TO": "ops@example.com",
                "ALERT_SMTP_USERNAME": "alert@example.com",
                "ALERT_SMTP_PASSWORD": "super-secret-value",
            }
            subprocess.run(
                [
                    str(_RENDER_SCRIPT),
                    "--render-only",
                    str(dual_yml),
                    "--password-file",
                    str(pass_file),
                ],
                check=True,
                capture_output=True,
                text=True,
                env=env_dual,
            )
            dual_text = dual_yml.read_text(encoding="utf-8")
            self.assertNotIn("super-secret-value", dual_text)
            self.assertIn("auth_password_file:", dual_text)
            self.assertEqual(pass_file.read_text(encoding="utf-8"), "super-secret-value")
            self.assertEqual(pass_file.stat().st_mode & 0o777, 0o600)

            if yaml is not None:
                parsed_f = yaml.safe_load(feishu_text)
                parsed_d = yaml.safe_load(dual_text)
                self.assertEqual(
                    {r["name"] for r in parsed_f["receivers"]},
                    {"null", "feishu-only", "critical-dual"},
                )
                crit = next(r for r in parsed_d["receivers"] if r["name"] == "critical-dual")
                self.assertEqual(len(crit["email_configs"]), 1)
                self.assertEqual(crit["email_configs"][0]["auth_password_file"], str(pass_file))

    def test_render_preserves_ampersand_and_pipe_in_feishu_url(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out_yml = Path(tmp) / "am-special-url.yml"
            special_url = "http://relay.local:8080/webhook?a=1&b=2|3"
            subprocess.run(
                [str(_RENDER_SCRIPT), "--render-only", str(out_yml)],
                check=True,
                capture_output=True,
                text=True,
                env={
                    "PATH": "/usr/local/bin:/usr/bin:/bin",
                    "ALERTMANAGER_FEISHU_URL": special_url,
                },
            )
            rendered = out_yml.read_text(encoding="utf-8")
            self.assertIn(f'url: "{special_url}"', rendered)
            if yaml is not None:
                parsed = yaml.safe_load(rendered)
                feishu_rcvr = next(r for r in parsed["receivers"] if r["name"] == "feishu-only")
                self.assertEqual(feishu_rcvr["webhook_configs"][0]["url"], special_url)

    def test_render_rejects_newlines_and_invalid_tls_flag(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out_yml = Path(tmp) / "bad.yml"
            res_nl = subprocess.run(
                [str(_RENDER_SCRIPT), "--render-only", str(out_yml)],
                capture_output=True,
                text=True,
                env={
                    "PATH": "/usr/local/bin:/usr/bin:/bin",
                    "ALERT_SMTP_SMARTHOST": "smtp.example.com:465",
                    "ALERT_SMTP_FROM": "alert@example.com",
                    "ALERT_SMTP_TO": "ops@example.com\ninjected: true",
                },
            )
            self.assertNotEqual(res_nl.returncode, 0)

            res_tls = subprocess.run(
                [str(_RENDER_SCRIPT), "--render-only", str(out_yml)],
                capture_output=True,
                text=True,
                env={
                    "PATH": "/usr/local/bin:/usr/bin:/bin",
                    "ALERT_SMTP_REQUIRE_TLS": "invalid",
                },
            )
            self.assertNotEqual(res_tls.returncode, 0)

    def test_alerts_yml_has_unique_names_and_new_rules(self) -> None:
        if yaml is None:
            self.skipTest("PyYAML not installed")
        doc = yaml.safe_load(_ALERTS_FILE.read_text(encoding="utf-8"))
        names = [r["alert"] for g in doc["groups"] for r in g["rules"]]
        self.assertEqual(len(names), len(set(names)))
        self.assertGreaterEqual(len(names), 28)
        self.assertIn("OriLowTraffic5xxSpike", names)
        self.assertIn("OriPGBackupFailed", names)
        self.assertIn("OriPGBackupStale", names)


if __name__ == "__main__":
    unittest.main()
