import base64
import hashlib
import hmac
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib.util
import json
import os
from pathlib import Path
import socket
import threading
import unittest
from unittest import mock
import urllib.error
import urllib.parse
import urllib.request

_RELAY_PATH = Path(__file__).with_name("feishu-relay.py")
_SPEC = importlib.util.spec_from_file_location("feishu_relay", _RELAY_PATH)
assert _SPEC is not None and _SPEC.loader is not None
feishu_relay = importlib.util.module_from_spec(_SPEC)
import sys

sys.modules["feishu_relay"] = feishu_relay
_SPEC.loader.exec_module(feishu_relay)


def _sample_payload(status: str = "firing", severity: str = "critical", count: int = 1) -> dict:
    alerts = []
    for i in range(count):
        alerts.append(
            {
                "status": status,
                "labels": {
                    "alertname": f"OriAlert{i}" if count > 1 else "OriRedirectorDown",
                    "severity": severity,
                    "job": "redirector",
                    "instance": f"redirector-{i}:9090",
                },
                "annotations": {
                    "summary": f"摘要 {i}",
                    "description": f"详细描述 {i}",
                },
                "startsAt": "2026-12-03T06:00:00Z",
            }
        )
    return {
        "version": "4",
        "status": status,
        "groupLabels": {"alertname": "OriRedirectorDown"},
        "commonLabels": {"alertname": "OriRedirectorDown", "severity": severity, "job": "redirector"},
        "commonAnnotations": {"summary": "redirector 不可达", "description": "请检查实例状态"},
        "alerts": alerts,
    }


class FeishuRelayUnitTest(unittest.TestCase):
    def test_gen_feishu_sign_matches_spec(self) -> None:
        ts = "1733205600"
        secret = "test-secret-key"
        expected = base64.b64encode(
            hmac.new(f"{ts}\n{secret}".encode("utf-8"), b"", hashlib.sha256).digest()
        ).decode("utf-8")
        self.assertEqual(feishu_relay.gen_feishu_sign(ts, secret), expected)

    def test_build_card_variants_and_truncation(self) -> None:
        cfg = feishu_relay.RelayConfig(
            feishu_webhook_url="https://open.feishu.cn/open-apis/bot/v2/hook/dummy",
            feishu_secret="sec-123",
            ori_env="production",
            console_host="console.example.com",
            public_host="s.example.com",
            grafana_url="https://grafana.example.com",
            runbook_url="https://github.com/example/ori/blob/main/docs/runbook.md",
            tz_offset_hours=8,
        )

        critical_card = feishu_relay.build_feishu_card(_sample_payload("firing", "critical"), cfg, now=1733205600)
        self.assertEqual(critical_card["msg_type"], "interactive")
        self.assertEqual(critical_card["timestamp"], "1733205600")
        self.assertIsInstance(critical_card["timestamp"], str)
        self.assertEqual(critical_card["sign"], feishu_relay.gen_feishu_sign("1733205600", "sec-123"))
        self.assertEqual(critical_card["card"]["header"]["template"], "red")
        self.assertIn("严重告警", critical_card["card"]["header"]["title"]["content"])

        warning_card = feishu_relay.build_feishu_card(_sample_payload("firing", "warning"), cfg, now=1733205600)
        self.assertEqual(warning_card["card"]["header"]["template"], "orange")

        resolved_card = feishu_relay.build_feishu_card(_sample_payload("resolved", "critical"), cfg, now=1733205600)
        self.assertEqual(resolved_card["card"]["header"]["template"], "green")
        self.assertIn("已恢复", resolved_card["card"]["header"]["title"]["content"])

        many_card = feishu_relay.build_feishu_card(
            _sample_payload("firing", "warning", count=12),
            feishu_relay.RelayConfig(),
            now=1733205600,
        )
        self.assertNotIn("timestamp", many_card)
        self.assertNotIn("sign", many_card)
        joined = json.dumps(many_card, ensure_ascii=False)
        self.assertIn("另有 2 条同组告警", joined)


class FeishuRelayHTTPTest(unittest.TestCase):
    _NO_PROXY_OPENER = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    def setUp(self) -> None:
        super().setUp()
        env_patch = mock.patch.dict(
            os.environ,
            {"http_proxy": "", "https_proxy": "", "HTTP_PROXY": "", "HTTPS_PROXY": ""},
        )
        env_patch.start()
        self.addCleanup(env_patch.stop)

    def _open(self, req_or_url: object):
        return self._NO_PROXY_OPENER.open(req_or_url, timeout=5)  # type: ignore[arg-type]

    def _start_server(self, handler_cls: type[BaseHTTPRequestHandler]) -> tuple[ThreadingHTTPServer, str]:
        srv = ThreadingHTTPServer(("127.0.0.1", 0), handler_cls)
        srv.daemon_threads = True
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        self.addCleanup(lambda: (srv.shutdown(), srv.server_close()))
        host, port = srv.server_address
        return srv, f"http://{host}:{port}"

    def test_http_forwarding_and_error_handling(self) -> None:
        received: list[dict] = []
        upstream_resp = {"code": 0, "msg": "success"}

        class MockFeishuHandler(BaseHTTPRequestHandler):
            def log_message(self, format: str, *args: object) -> None:
                return

            def do_POST(self) -> None:  # noqa: N802
                n = int(self.headers.get("Content-Length", "0"))
                body = json.loads(self.rfile.read(n).decode("utf-8"))
                received.append(body)
                out = json.dumps(upstream_resp).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(out)))
                self.end_headers()
                self.wfile.write(out)

        _, upstream_url = self._start_server(MockFeishuHandler)
        cfg = feishu_relay.RelayConfig(
            feishu_webhook_url=f"{upstream_url}/hook",
            feishu_secret="my-secret",
        )
        _, relay_url = self._start_server(feishu_relay.make_handler(cfg))

        # 1. /healthz
        with self._open(f"{relay_url}/healthz") as resp:
            self.assertEqual(resp.status, 200)
            self.assertEqual(json.loads(resp.read().decode("utf-8"))["status"], "ok")

        # 2. Valid webhook -> 200 + signed payload forwarded
        req = urllib.request.Request(
            f"{relay_url}/webhook",
            data=json.dumps(_sample_payload()).encode("utf-8"),
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with self._open(req) as resp:
            self.assertEqual(resp.status, 200)
        self.assertEqual(len(received), 1)
        self.assertIsInstance(received[0]["timestamp"], str)
        self.assertEqual(
            received[0]["sign"],
            feishu_relay.gen_feishu_sign(received[0]["timestamp"], "my-secret"),
        )

        # 3. Upstream Feishu business error -> 502 so Alertmanager retries
        upstream_resp = {"code": 19021, "msg": "sign match fail"}
        req_fail = urllib.request.Request(
            f"{relay_url}/webhook",
            data=json.dumps(_sample_payload()).encode("utf-8"),
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with self.assertRaises(urllib.error.HTTPError) as ctx:
            self._open(req_fail)
        ctx.exception.close()
        self.assertEqual(ctx.exception.code, 502)

        # 4. Invalid JSON -> 400
        req_bad = urllib.request.Request(
            f"{relay_url}/webhook",
            data=b"{not-json",
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with self.assertRaises(urllib.error.HTTPError) as ctx_bad:
            self._open(req_bad)
        ctx_bad.exception.close()
        self.assertEqual(ctx_bad.exception.code, 400)

        # 5. Oversized payload -> 413 (send declared Content-Length without racing 1MiB sendall vs close)
        parsed_relay = urllib.parse.urlparse(relay_url)
        conn = http.client.HTTPConnection(parsed_relay.hostname, parsed_relay.port, timeout=5)
        try:
            conn.putrequest("POST", "/webhook")
            conn.putheader("Content-Type", "application/json")
            conn.putheader("Content-Length", str(feishu_relay.MAX_BODY_BYTES + 10))
            conn.endheaders()
            resp_big = conn.getresponse()
            resp_big.read()
            self.assertEqual(resp_big.status, 413)
        finally:
            conn.close()

    def test_empty_webhook_url_skips_without_upstream_call(self) -> None:
        _, relay_url = self._start_server(feishu_relay.make_handler(feishu_relay.RelayConfig()))
        req = urllib.request.Request(
            f"{relay_url}/webhook",
            data=json.dumps(_sample_payload()).encode("utf-8"),
            headers={"Content-Type": "application/json"},
            method="POST",
        )
        with self._open(req) as resp:
            self.assertEqual(resp.status, 200)
            body = json.loads(resp.read().decode("utf-8"))
            self.assertEqual(body["status"], "skipped")

    def test_missing_content_length_returns_411_and_http_error_closes_stream(self) -> None:
        _, relay_url = self._start_server(feishu_relay.make_handler(feishu_relay.RelayConfig()))
        parsed_relay = urllib.parse.urlparse(relay_url)
        conn = http.client.HTTPConnection(parsed_relay.hostname, parsed_relay.port, timeout=3)
        try:
            conn.putrequest("POST", "/webhook")
            conn.putheader("Content-Type", "application/json")
            conn.endheaders()
            resp = conn.getresponse()
            body = json.loads(resp.read().decode("utf-8"))
            self.assertEqual(resp.status, 411)
            self.assertEqual(body["error"], "content_length_required")
        finally:
            conn.close()

        closed = {"called": False}

        class FakeHTTPError(urllib.error.HTTPError):
            def close(self) -> None:
                closed["called"] = True
                super().close()

        err = FakeHTTPError("https://feishu.example/hook", 500, "boom", {}, None)  # type: ignore[arg-type]
        with mock.patch.object(feishu_relay.urllib.request, "urlopen", side_effect=err):
            ok, detail = feishu_relay.send_to_feishu("https://feishu.example/hook", {"msg_type": "interactive"})
        self.assertFalse(ok)
        self.assertEqual(detail, "http_status=500")
        self.assertTrue(closed["called"])

    def test_slow_client_socket_times_out_promptly(self) -> None:
        with mock.patch.object(feishu_relay, "REQUEST_READ_TIMEOUT_SECONDS", 0.2):
            _, relay_url = self._start_server(feishu_relay.make_handler(feishu_relay.RelayConfig()))
            parsed_relay = urllib.parse.urlparse(relay_url)
            assert parsed_relay.hostname is not None and parsed_relay.port is not None
            with socket.create_connection((parsed_relay.hostname, parsed_relay.port), timeout=2) as sock:
                sock.settimeout(2)
                sock.sendall(b"POST /webhook HTTP/1.1\r\nHost: localhost\r\nContent-Length: 100\r\n\r\n{")
                # Server should close the stalled connection after REQUEST_READ_TIMEOUT_SECONDS without hanging.
                data = sock.recv(1024)
                self.assertEqual(data, b"")


if __name__ == "__main__":
    unittest.main()
