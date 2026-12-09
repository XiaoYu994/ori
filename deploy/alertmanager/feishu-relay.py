#!/usr/bin/env python3
"""Lightweight Prometheus Alertmanager -> Feishu Interactive Card webhook relay.

Zero third-party dependencies (Python 3 stdlib only). Keeps Feishu webhook URL and
signing secret strictly out of application business binaries and Git config.
"""

from __future__ import annotations

import base64
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
import hashlib
import hmac
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
import signal
import sys
import threading
import time
from typing import Any
import urllib.error
import urllib.request

MAX_BODY_BYTES = 1024 * 1024  # 1 MiB
MAX_ALERTS_IN_CARD = 10
UPSTREAM_TIMEOUT_SECONDS = 10
REQUEST_READ_TIMEOUT_SECONDS = 15

DISPLAY_LABEL_KEYS = (
    "job",
    "instance",
    "kind",
    "task",
    "path",
    "scope",
    "stage",
    "outcome",
)

SEVERITY_RANK = {
    "critical": 3,
    "warning": 2,
    "info": 1,
}


@dataclass(frozen=True)
class RelayConfig:
    feishu_webhook_url: str = ""
    feishu_secret: str = ""
    ori_env: str = "production"
    public_host: str = ""
    console_host: str = ""
    grafana_url: str = ""
    runbook_url: str = ""
    tz_offset_hours: int = 8
    listen_port: int = 8080

    @classmethod
    def from_env(cls) -> RelayConfig:
        tz_raw = os.environ.get("ALERT_TZ_OFFSET_HOURS", "8").strip() or "8"
        port_raw = os.environ.get("LISTEN_PORT", "8080").strip() or "8080"
        return cls(
            feishu_webhook_url=os.environ.get("FEISHU_WEBHOOK_URL", "").strip(),
            feishu_secret=os.environ.get("FEISHU_WEBHOOK_SECRET", "").strip(),
            ori_env=os.environ.get("ORI_ENV", "production").strip() or "production",
            public_host=os.environ.get("ORI_PUBLIC_HOST", "").strip(),
            console_host=os.environ.get("ORI_CONSOLE_HOST", "").strip(),
            grafana_url=os.environ.get("GRAFANA_EXTERNAL_URL", "").strip(),
            runbook_url=os.environ.get("RUNBOOK_URL", "").strip(),
            tz_offset_hours=int(tz_raw),
            listen_port=int(port_raw),
        )


def log_json(level: str, msg: str, **fields: Any) -> None:
    record: dict[str, Any] = {
        "time": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "level": level.upper(),
        "service": "alertmanager-feishu",
        "msg": msg,
    }
    record.update(fields)
    sys.stdout.write(json.dumps(record, ensure_ascii=False) + "\n")
    sys.stdout.flush()


def gen_feishu_sign(timestamp: str, secret: str) -> str:
    """Compute Feishu custom bot HMAC-SHA256 signature.

    Spec: Base64(HMAC-SHA256(key=f"{timestamp}\\n{secret}", msg=b""))
    """
    string_to_sign = f"{timestamp}\n{secret}".encode("utf-8")
    digest = hmac.new(string_to_sign, b"", digestmod=hashlib.sha256).digest()
    return base64.b64encode(digest).decode("utf-8")


def _format_iso_time(raw: str, tz: timezone) -> str:
    if not raw:
        return ""
    try:
        normalized = raw.replace("Z", "+00:00")
        dt = datetime.fromisoformat(normalized)
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=timezone.utc)
        return dt.astimezone(tz).strftime("%Y-%m-%d %H:%M:%S %Z")
    except ValueError:
        return raw


def _pick_severity(payload: dict[str, Any]) -> str:
    common_labels = payload.get("commonLabels")
    if isinstance(common_labels, dict):
        sev = str(common_labels.get("severity", "")).lower()
        if sev in SEVERITY_RANK:
            return sev
    best_sev = "warning"
    best_rank = 0
    alerts = payload.get("alerts")
    if isinstance(alerts, list):
        for alert in alerts:
            if not isinstance(alert, dict):
                continue
            labels = alert.get("labels") or {}
            sev = str(labels.get("severity", "")).lower()
            rank = SEVERITY_RANK.get(sev, 0)
            if rank > best_rank:
                best_rank = rank
                best_sev = sev
    return best_sev


def build_feishu_card(
    payload: dict[str, Any],
    cfg: RelayConfig,
    now: int | None = None,
) -> dict[str, Any]:
    """Build a Feishu interactive card payload from an Alertmanager webhook body."""
    status = str(payload.get("status", "firing")).lower()
    severity = _pick_severity(payload)
    alerts_raw = payload.get("alerts")
    alerts: list[dict[str, Any]] = (
        [a for a in alerts_raw if isinstance(a, dict)]
        if isinstance(alerts_raw, list)
        else []
    )
    group_labels = payload.get("groupLabels")
    alertname = ""
    if isinstance(group_labels, dict):
        alertname = str(group_labels.get("alertname", "")).strip()
    if not alertname and alerts:
        alertname = str((alerts[0].get("labels") or {}).get("alertname", "")).strip()
    if not alertname:
        alertname = "Ori 告警通知"

    if status == "resolved":
        header_template = "green"
        header_prefix = "✅ [已恢复]"
    elif severity == "critical":
        header_template = "red"
        header_prefix = "🚨 [严重告警]"
    else:
        header_template = "orange"
        header_prefix = "⚠️ [告警通知]"

    count_suffix = f" ({len(alerts)})" if len(alerts) > 1 else ""
    title = f"{header_prefix} {alertname}{count_suffix}"

    tz = timezone(timedelta(hours=cfg.tz_offset_hours), name=f"UTC{cfg.tz_offset_hours:+d}")
    ts = int(now if now is not None else time.time())
    sent_at = datetime.fromtimestamp(ts, tz=tz).strftime("%Y-%m-%d %H:%M:%S %Z")

    meta_parts = [f"**环境**：`{cfg.ori_env}`"]
    hosts = [h for h in (cfg.console_host, cfg.public_host) if h]
    if hosts:
        meta_parts.append(f"**域名**：`{' / '.join(hosts)}`")
    meta_parts.append(f"**级别**：`{severity}`")
    meta_parts.append(f"**时间**：{sent_at}")

    elements: list[dict[str, Any]] = [
        {
            "tag": "div",
            "text": {
                "tag": "lark_md",
                "content": "  |  ".join(meta_parts),
            },
        },
        {"tag": "hr"},
    ]

    if not alerts:
        common_ann = payload.get("commonAnnotations") or {}
        summary = str(common_ann.get("summary", "")).strip()
        description = str(common_ann.get("description", "")).strip()
        fallback_lines = []
        if summary:
            fallback_lines.append(f"**摘要**：{summary}")
        if description:
            fallback_lines.append(f"**详情**：{description}")
        if not fallback_lines:
            fallback_lines.append("收到 Alertmanager 空告警列表，请检查路由规则。")
        elements.append(
            {
                "tag": "div",
                "text": {"tag": "lark_md", "content": "\n".join(fallback_lines)},
            }
        )
    else:
        for idx, alert in enumerate(alerts[:MAX_ALERTS_IN_CARD]):
            labels = alert.get("labels") if isinstance(alert.get("labels"), dict) else {}
            annotations = (
                alert.get("annotations") if isinstance(alert.get("annotations"), dict) else {}
            )
            a_name = str(labels.get("alertname", alertname))
            a_sev = str(labels.get("severity", severity))
            a_status = str(alert.get("status", status)).lower()
            state_badge = "已恢复" if a_status == "resolved" else "触发中"

            tag_items = [
                f"`{k}={labels[k]}`"
                for k in DISPLAY_LABEL_KEYS
                if labels.get(k) not in (None, "")
            ]
            lines = [f"**{idx + 1}. {a_name}**（{state_badge} · `{a_sev}`）"]
            if tag_items:
                lines.append(f"**维度**：{' '.join(tag_items)}")
            summary = str(annotations.get("summary", "")).strip()
            description = str(annotations.get("description", "")).strip()
            if summary:
                lines.append(f"**摘要**：{summary}")
            if description:
                lines.append(f"**详情**：{description}")
            starts_at = _format_iso_time(str(alert.get("startsAt", "")), tz)
            if starts_at:
                lines.append(f"**开始时间**：{starts_at}")

            elements.append(
                {
                    "tag": "div",
                    "text": {"tag": "lark_md", "content": "\n".join(lines)},
                }
            )
        if len(alerts) > MAX_ALERTS_IN_CARD:
            remaining = len(alerts) - MAX_ALERTS_IN_CARD
            elements.append(
                {
                    "tag": "div",
                    "text": {
                        "tag": "lark_md",
                        "content": f"_…… 另有 {remaining} 条同组告警未在卡片展开，请在 Grafana / Alertmanager 查看。_",
                    },
                }
            )

    links = []
    if cfg.grafana_url:
        links.append(f"[打开 Grafana 看板]({cfg.grafana_url})")
    if cfg.runbook_url:
        links.append(f"[查看排障手册 Runbook]({cfg.runbook_url})")
    if links:
        elements.append({"tag": "hr"})
        elements.append(
            {
                "tag": "div",
                "text": {"tag": "lark_md", "content": "  ·  ".join(links)},
            }
        )

    body: dict[str, Any] = {
        "msg_type": "interactive",
        "card": {
            "config": {"wide_screen_mode": True},
            "header": {
                "title": {"tag": "plain_text", "content": title},
                "template": header_template,
            },
            "elements": elements,
        },
    }
    if cfg.feishu_secret:
        # Feishu v2 hook requires timestamp as string to avoid 19021 sign match fail.
        ts_str = str(ts)
        body["timestamp"] = ts_str
        body["sign"] = gen_feishu_sign(ts_str, cfg.feishu_secret)
    return body


def send_to_feishu(
    webhook_url: str,
    card_payload: dict[str, Any],
    timeout: int = UPSTREAM_TIMEOUT_SECONDS,
) -> tuple[bool, str]:
    data = json.dumps(card_payload, ensure_ascii=False).encode("utf-8")
    req = urllib.request.Request(
        webhook_url,
        data=data,
        headers={"Content-Type": "application/json; charset=utf-8"},
        method="POST",
    )
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            status_code = getattr(resp, "status", 200)
            raw_body = resp.read().decode("utf-8", errors="replace")
    except urllib.error.HTTPError as exc:
        try:
            return False, f"http_status={exc.code}"
        finally:
            exc.close()
    except (urllib.error.URLError, TimeoutError, OSError) as exc:
        return False, f"network_error={type(exc).__name__}"

    if status_code < 200 or status_code >= 300:
        return False, f"http_status={status_code}"

    if not raw_body.strip():
        return True, "ok"

    try:
        parsed = json.loads(raw_body)
    except json.JSONDecodeError:
        return False, "invalid_upstream_json"

    if not isinstance(parsed, dict):
        return False, "unexpected_upstream_json_type"

    if "code" in parsed:
        if parsed.get("code") == 0:
            return True, "ok"
        return False, f"feishu_code={parsed.get('code')} msg={parsed.get('msg', '')}"
    if "StatusCode" in parsed:
        if parsed.get("StatusCode") == 0:
            return True, "ok"
        return False, f"feishu_status_code={parsed.get('StatusCode')}"
    return True, "ok"


def make_handler(cfg: RelayConfig) -> type[BaseHTTPRequestHandler]:
    class RelayHandler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def setup(self) -> None:
            super().setup()
            self.connection.settimeout(REQUEST_READ_TIMEOUT_SECONDS)

        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            # Silence default BaseHTTPRequestHandler stderr logging; we emit structured JSON.
            return

        def _send_json(self, status: HTTPStatus, body: dict[str, Any], close_conn: bool = False) -> None:
            raw = json.dumps(body, ensure_ascii=False).encode("utf-8")
            self.send_response(status.value)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Content-Length", str(len(raw)))
            if close_conn:
                self.send_header("Connection", "close")
                self.close_connection = True
            self.end_headers()
            self.wfile.write(raw)

        def do_GET(self) -> None:  # noqa: N802
            if self.path.split("?", 1)[0] == "/healthz":
                self._send_json(HTTPStatus.OK, {"status": "ok"})
                return
            self._send_json(HTTPStatus.NOT_FOUND, {"error": "not_found"})

        def do_POST(self) -> None:  # noqa: N802
            if self.path.split("?", 1)[0] != "/webhook":
                self._send_json(HTTPStatus.NOT_FOUND, {"error": "not_found"})
                return

            content_len_raw = self.headers.get("Content-Length")
            if content_len_raw is None:
                self._send_json(
                    HTTPStatus.LENGTH_REQUIRED,
                    {"error": "content_length_required"},
                    close_conn=True,
                )
                return
            try:
                content_len = int(content_len_raw)
            except ValueError:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid_content_length"})
                return
            if content_len < 0:
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid_content_length"})
                return
            if content_len > MAX_BODY_BYTES:
                self._send_json(HTTPStatus.REQUEST_ENTITY_TOO_LARGE, {"error": "payload_too_large"}, close_conn=True)
                return
            raw = self.rfile.read(content_len)

            try:
                payload = json.loads(raw.decode("utf-8"))
            except (UnicodeDecodeError, json.JSONDecodeError):
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "invalid_json"})
                return

            if not isinstance(payload, dict):
                self._send_json(HTTPStatus.BAD_REQUEST, {"error": "payload_must_be_object"})
                return

            alert_count = len(payload.get("alerts") or []) if isinstance(payload.get("alerts"), list) else 0
            status_val = str(payload.get("status", "firing"))
            alertname = str((payload.get("groupLabels") or {}).get("alertname", ""))

            if not cfg.feishu_webhook_url:
                log_json(
                    "WARN",
                    "FEISHU_WEBHOOK_URL is empty; dropping alert notification without retry",
                    alertname=alertname,
                    status=status_val,
                    alerts=alert_count,
                )
                self._send_json(HTTPStatus.OK, {"status": "skipped", "reason": "webhook_url_empty"})
                return

            card = build_feishu_card(payload, cfg)
            ok, detail = send_to_feishu(cfg.feishu_webhook_url, card)
            if not ok:
                log_json(
                    "ERROR",
                    "failed to forward alert to feishu",
                    alertname=alertname,
                    status=status_val,
                    alerts=alert_count,
                    detail=detail,
                )
                self._send_json(HTTPStatus.BAD_GATEWAY, {"error": "feishu_delivery_failed", "detail": detail})
                return

            log_json(
                "INFO",
                "forwarded alert to feishu",
                alertname=alertname,
                status=status_val,
                alerts=alert_count,
            )
            self._send_json(HTTPStatus.OK, {"status": "sent"})

    return RelayHandler


def main() -> int:
    cfg = RelayConfig.from_env()
    if not cfg.feishu_webhook_url:
        log_json("WARN", "starting alertmanager-feishu relay with empty FEISHU_WEBHOOK_URL")
    else:
        log_json(
            "INFO",
            "starting alertmanager-feishu relay",
            port=cfg.listen_port,
            signed=bool(cfg.feishu_secret),
            ori_env=cfg.ori_env,
        )

    server = ThreadingHTTPServer(("0.0.0.0", cfg.listen_port), make_handler(cfg))
    server.daemon_threads = True

    def _shutdown_handler(signum: int, _frame: Any) -> None:
        log_json("INFO", "received shutdown signal", signal=signum)
        threading.Thread(target=server.shutdown, daemon=True).start()

    signal.signal(signal.SIGTERM, _shutdown_handler)
    signal.signal(signal.SIGINT, _shutdown_handler)

    try:
        server.serve_forever()
    finally:
        server.server_close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
