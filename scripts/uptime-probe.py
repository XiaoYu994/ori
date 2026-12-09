#!/usr/bin/env python3
"""External black-box uptime, ops-isolation, and TLS certificate probe for Ori.

Intended to run out-of-band (e.g. GitHub Actions cron every 15m) so total host
outages, Caddy/TLS expiry, or public /metrics leaks are detected and pushed to
Feishu + SMTP immediately. Uses Python 3 stdlib only.
"""

from __future__ import annotations

import argparse
import base64
from dataclasses import dataclass
from datetime import datetime, timedelta, timezone
from email.message import EmailMessage
import hashlib
import hmac
import json
import os
import smtplib
import socket
import ssl
import sys
import time
from typing import Any, Callable
import urllib.error
import urllib.parse
import urllib.request


class _NoRedirectHandler(urllib.request.HTTPRedirectHandler):
    def redirect_request(  # type: ignore[override]
        self,
        req: urllib.request.Request,
        fp: Any,
        code: int,
        msg: str,
        headers: Any,
        newurl: str,
    ) -> urllib.request.Request | None:
        return None


_OPENER = urllib.request.build_opener(_NoRedirectHandler())


@dataclass(frozen=True)
class ProbeConfig:
    console_url: str = ""
    public_url: str = ""
    short_code: str = ""
    cert_min_days: int = 14
    timeout_seconds: int = 10
    retries: int = 2
    feishu_webhook_url: str = ""
    feishu_secret: str = ""
    smtp_smarthost: str = ""
    smtp_from: str = ""
    smtp_to: str = ""
    smtp_username: str = ""
    smtp_password: str = ""
    smtp_require_tls: bool = True
    github_run_url: str = ""
    tz_offset_hours: int = 8

    @classmethod
    def from_env(cls) -> ProbeConfig:
        req_tls_raw = os.environ.get("ALERT_SMTP_REQUIRE_TLS", "true").strip().lower() or "true"
        return cls(
            console_url=os.environ.get("PROBE_CONSOLE_URL", "").strip().rstrip("/"),
            public_url=os.environ.get("PROBE_PUBLIC_URL", "").strip().rstrip("/"),
            short_code=os.environ.get("PROBE_SHORT_CODE", "").strip(),
            cert_min_days=int(os.environ.get("PROBE_CERT_MIN_DAYS", "14").strip() or "14"),
            timeout_seconds=int(os.environ.get("PROBE_TIMEOUT_SECONDS", "10").strip() or "10"),
            retries=int(os.environ.get("PROBE_RETRIES", "2").strip() or "2"),
            feishu_webhook_url=os.environ.get("FEISHU_WEBHOOK_URL", "").strip(),
            feishu_secret=os.environ.get("FEISHU_WEBHOOK_SECRET", "").strip(),
            smtp_smarthost=os.environ.get("ALERT_SMTP_SMARTHOST", "").strip(),
            smtp_from=os.environ.get("ALERT_SMTP_FROM", "").strip(),
            smtp_to=os.environ.get("ALERT_SMTP_TO", "").strip(),
            smtp_username=os.environ.get("ALERT_SMTP_USERNAME", "").strip(),
            smtp_password=os.environ.get("ALERT_SMTP_PASSWORD", ""),
            smtp_require_tls=req_tls_raw != "false",
            github_run_url=os.environ.get("GITHUB_RUN_URL", "").strip(),
            tz_offset_hours=int(os.environ.get("ALERT_TZ_OFFSET_HOURS", "8").strip() or "8"),
        )


@dataclass(frozen=True)
class CheckResult:
    name: str
    ok: bool
    detail: str
    latency_ms: float


def gen_feishu_sign(timestamp: str, secret: str) -> str:
    string_to_sign = f"{timestamp}\n{secret}".encode("utf-8")
    digest = hmac.new(string_to_sign, b"", digestmod=hashlib.sha256).digest()
    return base64.b64encode(digest).decode("utf-8")


def http_get_once(url: str, timeout: int) -> tuple[int, dict[str, str], bytes]:
    req = urllib.request.Request(
        url,
        headers={"User-Agent": "ori-uptime-probe/1.0"},
        method="GET",
    )
    try:
        with _OPENER.open(req, timeout=timeout) as resp:
            status = getattr(resp, "status", 200)
            headers = {k.lower(): v for k, v in resp.headers.items()}
            body = resp.read()
            return status, headers, body
    except urllib.error.HTTPError as exc:
        try:
            headers = {k.lower(): v for k, v in exc.headers.items()} if exc.headers else {}
            body = exc.read()
            return exc.code, headers, body
        finally:
            exc.close()


def check_tls_certificate(
    url: str,
    min_days: int,
    timeout: int,
    now_ts: float | None = None,
) -> tuple[bool, str]:
    parsed = urllib.parse.urlparse(url)
    if parsed.scheme.lower() != "https" or not parsed.hostname:
        return True, "non-https skipped"
    host = parsed.hostname
    port = parsed.port or 443
    ctx = ssl.create_default_context()
    with socket.create_connection((host, port), timeout=timeout) as raw_sock:
        with ctx.wrap_socket(raw_sock, server_hostname=host) as tls_sock:
            cert = tls_sock.getpeercert()
    if not cert or "notAfter" not in cert:
        return False, "peer certificate missing notAfter"
    not_after_ts = ssl.cert_time_to_seconds(str(cert["notAfter"]))
    current_ts = now_ts if now_ts is not None else time.time()
    days_left = (not_after_ts - current_ts) / 86400.0
    if days_left < min_days:
        return False, f"TLS cert expires in {days_left:.1f}d (< {min_days}d)"
    return True, f"TLS cert valid ({days_left:.1f}d remaining)"


def run_with_retries(
    name: str,
    fn: Callable[[], tuple[bool, str]],
    retries: int,
    retry_delay: float = 1.0,
) -> CheckResult:
    last_detail = ""
    t0 = time.monotonic()
    attempts = max(1, retries + 1)
    for attempt in range(attempts):
        try:
            ok, detail = fn()
        except Exception as exc:  # noqa: BLE001
            ok, detail = False, f"{type(exc).__name__}: {exc}"
        last_detail = detail
        if ok:
            elapsed = (time.monotonic() - t0) * 1000.0
            return CheckResult(name=name, ok=True, detail=detail, latency_ms=elapsed)
        if attempt + 1 < attempts and retry_delay > 0:
            time.sleep(retry_delay)
    elapsed = (time.monotonic() - t0) * 1000.0
    return CheckResult(name=name, ok=False, detail=last_detail, latency_ms=elapsed)


def run_all_probes(cfg: ProbeConfig, retry_delay: float = 1.0) -> list[CheckResult]:
    results: list[CheckResult] = []

    if cfg.console_url:
        cap_url = f"{cfg.console_url}/api/v1/capabilities"

        def _check_capabilities() -> tuple[bool, str]:
            status, _, body = http_get_once(cap_url, cfg.timeout_seconds)
            if status != 200:
                return False, f"expected 200, got {status}"
            try:
                data = json.loads(body.decode("utf-8"))
            except (UnicodeDecodeError, json.JSONDecodeError):
                return False, "response is not valid JSON"
            if not isinstance(data, dict) or "features" not in data:
                return False, "capabilities JSON missing 'features'"
            return True, "HTTP 200 + valid capabilities JSON"

        results.append(run_with_retries("console /api/v1/capabilities", _check_capabilities, cfg.retries, retry_delay))

        home_url = f"{cfg.console_url}/"

        def _check_console_home() -> tuple[bool, str]:
            status, _, _ = http_get_once(home_url, cfg.timeout_seconds)
            if status != 200:
                return False, f"expected 200, got {status}"
            return True, "HTTP 200"

        results.append(run_with_retries("console /", _check_console_home, cfg.retries, retry_delay))

        console_metrics_url = f"{cfg.console_url}/metrics"

        def _check_console_metrics_isolated() -> tuple[bool, str]:
            status, _, _ = http_get_once(console_metrics_url, cfg.timeout_seconds)
            if status != 404:
                return False, f"ops endpoint leaked! expected 404, got {status}"
            return True, "HTTP 404 (isolated)"

        results.append(
            run_with_retries(
                "console /metrics isolation",
                _check_console_metrics_isolated,
                cfg.retries,
                retry_delay,
            )
        )

        if cfg.console_url.startswith("https://"):
            results.append(
                run_with_retries(
                    "console TLS cert",
                    lambda u=cfg.console_url: check_tls_certificate(u, cfg.cert_min_days, cfg.timeout_seconds),
                    cfg.retries,
                    retry_delay,
                )
            )

    if cfg.public_url:
        if cfg.short_code:
            redir_url = f"{cfg.public_url}/r/{cfg.short_code}"

            def _check_redirect_live() -> tuple[bool, str]:
                status, headers, _ = http_get_once(redir_url, cfg.timeout_seconds)
                if status != 302:
                    return False, f"expected 302, got {status}"
                loc = headers.get("location", "").strip()
                if not loc:
                    return False, "302 missing Location header"
                return True, f"HTTP 302 -> {loc}"

            results.append(run_with_retries("public /r/{code}", _check_redirect_live, cfg.retries, retry_delay))
        else:
            probe_404_url = f"{cfg.public_url}/r/00000000"

            def _check_redirect_404() -> tuple[bool, str]:
                status, _, _ = http_get_once(probe_404_url, cfg.timeout_seconds)
                if status != 404:
                    return False, f"expected 404 for unknown Base62 probe, got {status}"
                return True, "HTTP 404 (redirector reachable)"

            results.append(run_with_retries("public /r/00000000", _check_redirect_404, cfg.retries, retry_delay))

        pub_metrics_url = f"{cfg.public_url}/metrics"

        def _check_pub_metrics_isolated() -> tuple[bool, str]:
            status, _, _ = http_get_once(pub_metrics_url, cfg.timeout_seconds)
            if status != 404:
                return False, f"ops endpoint leaked! expected 404, got {status}"
            return True, "HTTP 404 (isolated)"

        results.append(
            run_with_retries(
                "public /metrics isolation",
                _check_pub_metrics_isolated,
                cfg.retries,
                retry_delay,
            )
        )

        if cfg.public_url.startswith("https://"):
            results.append(
                run_with_retries(
                    "public TLS cert",
                    lambda u=cfg.public_url: check_tls_certificate(u, cfg.cert_min_days, cfg.timeout_seconds),
                    cfg.retries,
                    retry_delay,
                )
            )

    return results


def build_failure_card(
    cfg: ProbeConfig,
    results: list[CheckResult],
    now: int | None = None,
) -> dict[str, Any]:
    failed = [r for r in results if not r.ok]
    passed = [r for r in results if r.ok]
    tz = timezone(timedelta(hours=cfg.tz_offset_hours), name=f"UTC{cfg.tz_offset_hours:+d}")
    ts = int(now if now is not None else time.time())
    ts_text = datetime.fromtimestamp(ts, tz=tz).strftime("%Y-%m-%d %H:%M:%S %Z")

    lines = [
        f"**检测时间**：{ts_text}",
        f"**结果汇总**：{len(failed)} 项失败 / {len(passed)} 项正常",
    ]
    for r in failed:
        lines.append(f"- ❌ `{r.name}`：{r.detail}（{r.latency_ms:.0f}ms）")
    if cfg.github_run_url:
        lines.append(f"\n[查看 GitHub Actions 运行记录]({cfg.github_run_url})")

    body: dict[str, Any] = {
        "msg_type": "interactive",
        "card": {
            "config": {"wide_screen_mode": True},
            "header": {
                "title": {
                    "tag": "plain_text",
                    "content": f"🚨 [外部拨测告警] Ori 公网探测异常 ({len(failed)} 项)",
                },
                "template": "red",
            },
            "elements": [
                {
                    "tag": "div",
                    "text": {"tag": "lark_md", "content": "\n".join(lines)},
                }
            ],
        },
    }
    if cfg.feishu_secret:
        ts_str = str(ts)
        body["timestamp"] = ts_str
        body["sign"] = gen_feishu_sign(ts_str, cfg.feishu_secret)
    return body


def send_feishu_alert(cfg: ProbeConfig, card: dict[str, Any]) -> None:
    if not cfg.feishu_webhook_url:
        return
    req = urllib.request.Request(
        cfg.feishu_webhook_url,
        data=json.dumps(card, ensure_ascii=False).encode("utf-8"),
        headers={"Content-Type": "application/json; charset=utf-8"},
        method="POST",
    )
    with urllib.request.urlopen(req, timeout=cfg.timeout_seconds) as resp:
        raw = resp.read().decode("utf-8", errors="replace")
        if raw.strip():
            parsed = json.loads(raw)
            if isinstance(parsed, dict):
                if "code" in parsed and parsed.get("code") != 0:
                    raise RuntimeError(f"feishu returned code={parsed.get('code')} msg={parsed.get('msg', '')}")
                if "StatusCode" in parsed and parsed.get("StatusCode") != 0:
                    raise RuntimeError(f"feishu returned StatusCode={parsed.get('StatusCode')}")


def send_smtp_alert(cfg: ProbeConfig, results: list[CheckResult]) -> None:
    if not (cfg.smtp_smarthost and cfg.smtp_from and cfg.smtp_to):
        return
    if ":" in cfg.smtp_smarthost:
        host, port_raw = cfg.smtp_smarthost.rsplit(":", 1)
        port = int(port_raw)
    else:
        host = cfg.smtp_smarthost
        port = 587

    failed = [r for r in results if not r.ok]
    msg = EmailMessage()
    msg["Subject"] = f"[Ori EXTERNAL PROBE] CRITICAL {len(failed)} check(s) failed"
    msg["From"] = cfg.smtp_from
    msg["To"] = cfg.smtp_to

    body_lines = ["Ori external black-box probe detected failures:", ""]
    for r in failed:
        body_lines.append(f"- [FAIL] {r.name}: {r.detail} ({r.latency_ms:.0f}ms)")
    if cfg.github_run_url:
        body_lines.extend(["", f"Run URL: {cfg.github_run_url}"])
    msg.set_content("\n".join(body_lines))

    if port == 465:
        with smtplib.SMTP_SSL(
            host,
            port,
            timeout=cfg.timeout_seconds,
            context=ssl.create_default_context(),
        ) as client:
            if cfg.smtp_username:
                client.login(cfg.smtp_username, cfg.smtp_password)
            client.send_message(msg)
    else:
        with smtplib.SMTP(host, port, timeout=cfg.timeout_seconds) as client:
            if cfg.smtp_require_tls:
                client.starttls(context=ssl.create_default_context())
            if cfg.smtp_username:
                client.login(cfg.smtp_username, cfg.smtp_password)
            client.send_message(msg)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Ori external uptime and TLS probe")
    parser.add_argument("--dry-run", action="store_true", help="Do not send Feishu or SMTP alerts on failure")
    args = parser.parse_args(argv)

    cfg = ProbeConfig.from_env()
    if not cfg.console_url and not cfg.public_url:
        print("uptime-probe: neither PROBE_CONSOLE_URL nor PROBE_PUBLIC_URL is set; skipping", file=sys.stderr)
        return 0

    results = run_all_probes(cfg)
    for r in results:
        tag = "PASS" if r.ok else "FAIL"
        print(f"[{tag}] {r.name}: {r.detail} ({r.latency_ms:.0f}ms)")

    failed = [r for r in results if not r.ok]
    if not failed:
        return 0

    if args.dry_run:
        print("uptime-probe: --dry-run enabled, skipping notifications", file=sys.stderr)
        return 1

    notify_errors: list[str] = []
    if cfg.feishu_webhook_url:
        try:
            send_feishu_alert(cfg, build_failure_card(cfg, results))
            print("uptime-probe: sent Feishu failure card")
        except Exception as exc:  # noqa: BLE001
            notify_errors.append(f"feishu: {type(exc).__name__}")
    if cfg.smtp_smarthost and cfg.smtp_from and cfg.smtp_to:
        try:
            send_smtp_alert(cfg, results)
            print("uptime-probe: sent SMTP failure email")
        except Exception as exc:  # noqa: BLE001
            notify_errors.append(f"smtp: {type(exc).__name__}")
    for err in notify_errors:
        print(f"uptime-probe: notification failed ({err})", file=sys.stderr)
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
