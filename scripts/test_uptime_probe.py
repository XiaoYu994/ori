from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib.util
import json
import os
from pathlib import Path
import ssl
import sys
import threading
import time
import unittest
from unittest import mock

_PROBE_PATH = Path(__file__).with_name("uptime-probe.py")
_SPEC = importlib.util.spec_from_file_location("uptime_probe", _PROBE_PATH)
assert _SPEC is not None and _SPEC.loader is not None
uptime_probe = importlib.util.module_from_spec(_SPEC)
sys.modules["uptime_probe"] = uptime_probe
_SPEC.loader.exec_module(uptime_probe)


class UptimeProbeTest(unittest.TestCase):
    def setUp(self) -> None:
        super().setUp()
        env_patch = mock.patch.dict(
            os.environ,
            {"http_proxy": "", "https_proxy": "", "HTTP_PROXY": "", "HTTPS_PROXY": ""},
        )
        env_patch.start()
        self.addCleanup(env_patch.stop)
        no_proxy_opener = uptime_probe.urllib.request.build_opener(
            uptime_probe.urllib.request.ProxyHandler({}),
            uptime_probe._NoRedirectHandler(),
        )
        patcher = mock.patch.object(uptime_probe, "_OPENER", no_proxy_opener)
        patcher.start()
        self.addCleanup(patcher.stop)

    def _start_mock_server(self, handler_cls: type[BaseHTTPRequestHandler]) -> str:
        srv = ThreadingHTTPServer(("127.0.0.1", 0), handler_cls)
        srv.daemon_threads = True
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        self.addCleanup(lambda: (srv.shutdown(), srv.server_close()))
        host, port = srv.server_address
        return f"http://{host}:{port}"

    def test_all_probes_pass_including_redirect_and_metrics_isolation(self) -> None:
        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: object) -> None:
                return

            def do_GET(self) -> None:  # noqa: N802
                if self.path == "/api/v1/capabilities":
                    body = json.dumps({"features": {"analytics": True}}).encode("utf-8")
                    self.send_response(200)
                    self.send_header("Content-Type", "application/json")
                    self.send_header("Content-Length", str(len(body)))
                    self.end_headers()
                    self.wfile.write(body)
                elif self.path == "/":
                    self.send_response(200)
                    self.send_header("Content-Length", "2")
                    self.end_headers()
                    self.wfile.write(b"ok")
                elif self.path == "/r/abc12345":
                    self.send_response(302)
                    self.send_header("Location", "https://go.dev")
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                else:
                    self.send_response(404)
                    self.send_header("Content-Length", "0")
                    self.end_headers()

        base = self._start_mock_server(Handler)
        cfg = uptime_probe.ProbeConfig(
            console_url=base,
            public_url=base,
            short_code="abc12345",
            retries=1,
        )
        results = uptime_probe.run_all_probes(cfg, retry_delay=0)
        self.assertEqual(len(results), 5)
        self.assertTrue(all(r.ok for r in results), results)

    def test_metrics_leak_and_capabilities_502_fail(self) -> None:
        class Handler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: object) -> None:
                return

            def do_GET(self) -> None:  # noqa: N802
                if self.path == "/api/v1/capabilities":
                    self.send_response(502)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                elif self.path == "/metrics":
                    self.send_response(200)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                elif self.path == "/r/00000000":
                    self.send_response(404)
                    self.send_header("Content-Length", "0")
                    self.end_headers()
                else:
                    self.send_response(200)
                    self.send_header("Content-Length", "0")
                    self.end_headers()

        base = self._start_mock_server(Handler)
        cfg = uptime_probe.ProbeConfig(console_url=base, public_url=base, retries=0)
        results = uptime_probe.run_all_probes(cfg, retry_delay=0)
        by_name = {r.name: r for r in results}
        self.assertFalse(by_name["console /api/v1/capabilities"].ok)
        self.assertFalse(by_name["console /metrics isolation"].ok)
        self.assertFalse(by_name["public /metrics isolation"].ok)
        self.assertTrue(by_name["public /r/00000000"].ok)

    def test_transient_retry_recovers(self) -> None:
        state = {"calls": 0}

        def flaky() -> tuple[bool, str]:
            state["calls"] += 1
            if state["calls"] < 2:
                return False, "temporary timeout"
            return True, "recovered"

        res = uptime_probe.run_with_retries("flaky", flaky, retries=2, retry_delay=0)
        self.assertTrue(res.ok)
        self.assertEqual(state["calls"], 2)

    def test_tls_certificate_threshold(self) -> None:
        now = 1733205600.0
        expiring_soon = time.strftime("%b %d %H:%M:%S %Y GMT", time.gmtime(now + 5 * 86400))
        healthy_later = time.strftime("%b %d %H:%M:%S %Y GMT", time.gmtime(now + 45 * 86400))

        fake_sock = mock.MagicMock()
        fake_ctx = mock.MagicMock()
        fake_ctx.wrap_socket.return_value.__enter__.return_value = fake_sock

        with (
            mock.patch("socket.create_connection") as mock_conn,
            mock.patch("ssl.create_default_context", return_value=fake_ctx),
        ):
            mock_conn.return_value.__enter__.return_value = mock.MagicMock()
            fake_sock.getpeercert.return_value = {"notAfter": expiring_soon}
            ok_low, detail_low = uptime_probe.check_tls_certificate("https://s.example.com", 14, 5, now_ts=now)
            self.assertFalse(ok_low)
            self.assertIn("expires in", detail_low)

            fake_sock.getpeercert.return_value = {"notAfter": healthy_later}
            ok_high, _ = uptime_probe.check_tls_certificate("https://s.example.com", 14, 5, now_ts=now)
            self.assertTrue(ok_high)

    def test_failure_triggers_signed_feishu_and_smtp_and_dry_run_skips(self) -> None:
        feishu_received: list[dict] = []

        class FeishuHandler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: object) -> None:
                return

            def do_POST(self) -> None:  # noqa: N802
                n = int(self.headers.get("Content-Length", "0"))
                feishu_received.append(json.loads(self.rfile.read(n).decode("utf-8")))
                out = json.dumps({"code": 0}).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(out)))
                self.end_headers()
                self.wfile.write(out)

        class BrokenAppHandler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: object) -> None:
                return

            def do_GET(self) -> None:  # noqa: N802
                self.send_response(503)
                self.send_header("Content-Length", "0")
                self.end_headers()

        feishu_base = self._start_mock_server(FeishuHandler)
        app_base = self._start_mock_server(BrokenAppHandler)

        cfg = uptime_probe.ProbeConfig(
            console_url=app_base,
            retries=0,
            feishu_webhook_url=f"{feishu_base}/hook",
            feishu_secret="probe-secret",
            smtp_smarthost="smtp.example.com:465",
            smtp_from="alert@example.com",
            smtp_to="ops@example.com",
            smtp_username="alert@example.com",
            smtp_password="pw",
            github_run_url="https://github.com/example/ori/actions/runs/1",
        )

        # --dry-run must not send notifications
        with (
            mock.patch.object(uptime_probe.ProbeConfig, "from_env", return_value=cfg),
            mock.patch("smtplib.SMTP_SSL") as mock_smtp_ssl,
        ):
            rc_dry = uptime_probe.main(["--dry-run"])
            self.assertEqual(rc_dry, 1)
            self.assertEqual(len(feishu_received), 0)
            mock_smtp_ssl.assert_not_called()

        # Real run sends signed Feishu card + SMTP
        with (
            mock.patch.object(uptime_probe.ProbeConfig, "from_env", return_value=cfg),
            mock.patch("smtplib.SMTP_SSL") as mock_smtp_ssl,
        ):
            rc = uptime_probe.main([])
            self.assertEqual(rc, 1)
            self.assertEqual(len(feishu_received), 1)
            self.assertIsInstance(feishu_received[0]["timestamp"], str)
            self.assertEqual(
                feishu_received[0]["sign"],
                uptime_probe.gen_feishu_sign(feishu_received[0]["timestamp"], "probe-secret"),
            )
            mock_smtp_ssl.assert_called_once()
            _, smtp_kwargs = mock_smtp_ssl.call_args
            tls_ctx = smtp_kwargs.get("context")
            self.assertIsInstance(tls_ctx, ssl.SSLContext)
            assert isinstance(tls_ctx, ssl.SSLContext)
            self.assertEqual(tls_ctx.verify_mode, ssl.CERT_REQUIRED)
            self.assertTrue(tls_ctx.check_hostname)
            mock_smtp_ssl.return_value.__enter__.return_value.send_message.assert_called_once()


if __name__ == "__main__":
    unittest.main()
