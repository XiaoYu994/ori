import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import unittest
from unittest import mock
from urllib.parse import urlparse

try:
    import yaml  # type: ignore[import-untyped]
except ImportError:
    yaml = None

_REPO_ROOT = Path(__file__).resolve().parents[2]
_RENDER_SCRIPT = _REPO_ROOT / "deploy" / "alertmanager" / "render-config.sh"
_ALERTS_FILE = _REPO_ROOT / "deploy" / "alerts.yml"
_OVERVIEW_DASHBOARD = _REPO_ROOT / "deploy" / "grafana" / "dashboards" / "ori-overview.json"
_K8S_CONFIGMAP = _REPO_ROOT / "deploy" / "k8s" / "configmap.yaml"
_PROD_COMPOSE = _REPO_ROOT / "deploy" / "prod" / "docker-compose.prod.yml"

_ROUTE_REGEX_RE = re.compile(r'route=~"((?:\\.|[^"\\])*)"')
_VALID_PROMQL_SIMPLE_ESCAPES = {
    "\\": "\\",
    '"': '"',
    "a": "\a",
    "b": "\b",
    "f": "\f",
    "n": "\n",
    "r": "\r",
    "t": "\t",
    "v": "\v",
}


def _require_yaml(case: unittest.TestCase):
    """返回 PyYAML 模块；CI 环境下缺失必须失败而非静默跳过，防止 YAML 与告警规则校验形同虚设。"""
    if yaml is not None:
        return yaml
    if os.environ.get("CI"):
        case.fail("PyYAML is required in CI (install python3-yaml / PyYAML)")
    case.skipTest("PyYAML not installed")


def _unescape_promql_double_quoted(raw: str) -> str:
    """严格反转义 PromQL 双引号字符串；非法转义（如未双写的 \\{）会直接报错。"""
    out: list[str] = []
    i = 0
    while i < len(raw):
        ch = raw[i]
        if ch != "\\":
            out.append(ch)
            i += 1
            continue
        if i + 1 >= len(raw) or raw[i + 1] not in _VALID_PROMQL_SIMPLE_ESCAPES:
            bad = raw[i : i + 2]
            raise ValueError(f"invalid PromQL double-quoted escape: {bad!r}")
        out.append(_VALID_PROMQL_SIMPLE_ESCAPES[raw[i + 1]])
        i += 2
    return "".join(out)


def _extract_redirect_route_pattern(expr: str) -> str:
    match = _ROUTE_REGEX_RE.search(expr)
    if match is None:
        raise AssertionError(f"expected route=~\"...\" matcher in PromQL: {expr!r}")
    return _unescape_promql_double_quoted(match.group(1))


class RenderConfigTest(unittest.TestCase):
    def _assert_redirect_route_regex(self, expr: str) -> None:
        self.assertNotIn('route="GET /r/{code}"', expr)
        pattern = _extract_redirect_route_pattern(expr)
        self.assertIsNotNone(re.fullmatch(pattern, "GET /r/{code}"), f"{pattern!r} must match GET /r/{{code}}")
        self.assertIsNotNone(re.fullmatch(pattern, "GET /{code}"), f"{pattern!r} must match custom-domain GET /{{code}}")
        for non_redirect in ("GET /healthz", "GET /readyz", "GET /r/{code}/extra", "POST /r/{code}", "unmatched"):
            self.assertIsNone(
                re.fullmatch(pattern, non_redirect),
                f"{pattern!r} must not match {non_redirect!r}",
            )

    def test_require_yaml_fails_in_ci_and_skips_locally(self) -> None:
        with mock.patch.object(sys.modules[__name__], "yaml", None):
            with mock.patch.dict(os.environ, {"CI": "true"}, clear=False):
                with self.assertRaises(AssertionError):
                    _require_yaml(self)
            env_without_ci = {k: v for k, v in os.environ.items() if k != "CI"}
            with mock.patch.dict(os.environ, env_without_ci, clear=True):
                with self.assertRaises(unittest.SkipTest):
                    _require_yaml(self)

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

            y = _require_yaml(self)
            parsed_f = y.safe_load(feishu_text)
            parsed_d = y.safe_load(dual_text)
            self.assertEqual(
                {r["name"] for r in parsed_f["receivers"]},
                {"null", "feishu-only", "critical-dual"},
            )
            crit = next(r for r in parsed_d["receivers"] if r["name"] == "critical-dual")
            self.assertEqual(len(crit["email_configs"]), 1)
            self.assertEqual(crit["email_configs"][0]["auth_password_file"], str(pass_file))
            # Alertmanager v0.28.1 对 465 端口走隐式 TLS（tls.Dial），require_tls 必须置 false 以免再强求 STARTTLS 失败。
            self.assertIs(crit["email_configs"][0]["require_tls"], False)

    def test_render_smtp_require_tls_port_465_vs_587(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            tmp_dir = Path(tmp)
            yml_465 = tmp_dir / "am-465.yml"
            yml_587_default = tmp_dir / "am-587-default.yml"
            yml_587_false = tmp_dir / "am-587-false.yml"

            base_env = {
                "PATH": "/usr/local/bin:/usr/bin:/bin",
                "ALERT_SMTP_FROM": "alert@example.com",
                "ALERT_SMTP_TO": "ops@example.com",
            }
            res_465 = subprocess.run(
                [str(_RENDER_SCRIPT), "--render-only", str(yml_465)],
                check=True,
                capture_output=True,
                text=True,
                env={
                    **base_env,
                    "ALERT_SMTP_SMARTHOST": "smtp.qq.com:465",
                    "ALERT_SMTP_REQUIRE_TLS": "true",
                },
            )
            self.assertIn("require_tls=false", res_465.stderr)
            self.assertIn("require_tls: false", yml_465.read_text(encoding="utf-8"))

            subprocess.run(
                [str(_RENDER_SCRIPT), "--render-only", str(yml_587_default)],
                check=True,
                capture_output=True,
                text=True,
                env={
                    **base_env,
                    "ALERT_SMTP_SMARTHOST": "smtp.qq.com:587",
                },
            )
            self.assertIn("require_tls: true", yml_587_default.read_text(encoding="utf-8"))

            subprocess.run(
                [str(_RENDER_SCRIPT), "--render-only", str(yml_587_false)],
                check=True,
                capture_output=True,
                text=True,
                env={
                    **base_env,
                    "ALERT_SMTP_SMARTHOST": "smtp.qq.com:587",
                    "ALERT_SMTP_REQUIRE_TLS": "false",
                },
            )
            self.assertIn("require_tls: false", yml_587_false.read_text(encoding="utf-8"))

            y = _require_yaml(self)
            for path, want_tls in (
                (yml_465, False),
                (yml_587_default, True),
                (yml_587_false, False),
            ):
                parsed = y.safe_load(path.read_text(encoding="utf-8"))
                crit = next(r for r in parsed["receivers"] if r["name"] == "critical-dual")
                self.assertIs(crit["email_configs"][0]["require_tls"], want_tls)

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
            y = _require_yaml(self)
            parsed = y.safe_load(rendered)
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
        y = _require_yaml(self)
        doc = y.safe_load(_ALERTS_FILE.read_text(encoding="utf-8"))
        names = [r["alert"] for g in doc["groups"] for r in g["rules"]]
        self.assertEqual(len(names), len(set(names)))
        self.assertGreaterEqual(len(names), 28)
        self.assertIn("OriLowTraffic5xxSpike", names)
        self.assertIn("OriPGBackupFailed", names)
        self.assertIn("OriPGBackupStale", names)

    def test_alerts_yml_redirect_latency_and_periodic_stale_rules(self) -> None:
        y = _require_yaml(self)
        doc = y.safe_load(_ALERTS_FILE.read_text(encoding="utf-8"))
        rules = {r["alert"]: r for g in doc["groups"] for r in g["rules"]}

        self._assert_redirect_route_regex(rules["OriRedirectHighLatency"]["expr"])

        stale_expr = rules["OriPeriodicTaskStale"]["expr"]
        self.assertIn("ori_periodic_task_interval_seconds", stale_expr)
        self.assertIn("ori_periodic_task_last_success_timestamp_seconds", stale_expr)
        self.assertIn("clamp_min(", stale_expr)
        self.assertIn("7200", stale_expr)

    def test_grafana_overview_matches_custom_domain_redirect_routes(self) -> None:
        dashboard = json.loads(_OVERVIEW_DASHBOARD.read_text(encoding="utf-8"))
        redirect_exprs: list[str] = []
        for panel in dashboard.get("panels", []):
            for target in panel.get("targets", []):
                expr = target.get("expr", "")
                self.assertNotIn('route="GET /r/{code}"', expr)
                if 'job="redirector"' in expr and "route=~" in expr:
                    redirect_exprs.append(expr)
        self.assertEqual(len(redirect_exprs), 6)
        for expr in redirect_exprs:
            self._assert_redirect_route_regex(expr)

    def test_k8s_configmap_and_prod_compose_redis_healthcheck(self) -> None:
        y = _require_yaml(self)
        cm = y.safe_load(_K8S_CONFIGMAP.read_text(encoding="utf-8"))
        app_cfg = y.safe_load(cm["data"]["config.yaml"])
        base_host = urlparse(app_cfg["console"]["public_base_url"]).hostname
        self.assertTrue(base_host)
        self.assertIn(base_host, app_cfg["redirector"]["public_hosts"])

        compose = y.safe_load(_PROD_COMPOSE.read_text(encoding="utf-8"))
        redis_svc = compose["services"]["redis"]
        self.assertIn("REDIS_PASSWORD", redis_svc["environment"]["REDISCLI_AUTH"])
        hc_test = redis_svc["healthcheck"]["test"]
        self.assertEqual(hc_test, ["CMD", "redis-cli", "-e", "ping"])


if __name__ == "__main__":
    unittest.main()
