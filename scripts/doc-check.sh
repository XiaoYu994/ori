#!/bin/sh
# 校验仓库文档体系完整性与防漂移门禁：
# 1. Markdown 相对路径链接全部指向真实存在的文件（跳过代码块与行内代码）；
# 2. docs/adr/、docs/domains/、docs/postmortems/ 目录索引零遗漏；
# 3. Markdown 文档零悬空 ADR NNNN 引用；
# 4. 代码注释、配置文件、脚本与 Makefile 不绑定 ADR NNNN 编号（跳过 migrations/ 历史 SQL）；
# 5. 所有 ADR 具备必备决策章节（状态 / 背景 / 不做什么 / 后果）且篇幅 <= 100 行；
# 6. 活文档反引号内的仓库路径与 make 目标真实存在（豁免 gitignore 运行期生成物）；
# 7. 活文档 <!-- last-reviewed: YYYY-MM-DD --> 新鲜度软提醒（仅 WARN，不阻断 CI）。
set -eu

exec python3 - <<'PY'
import datetime
from pathlib import Path
import re
import subprocess
import sys

ROOT = Path(".").resolve()
errors: list[str] = []
warnings: list[str] = []

# 1. 收集有效 ADR 编号（以 docs/adr/NNNN-*.md 为唯一事实来源，校验从 0001 连续无重号）
adr_dir = ROOT / "docs" / "adr"
valid_adrs: set[str] = set()
adr_files = sorted(adr_dir.glob("[0-9][0-9][0-9][0-9]-*.md"))
for idx, f in enumerate(adr_files, 1):
    num = f.name[:4]
    expected = f"{idx:04d}"
    if num != expected:
        errors.append(
            f"docs/adr/{f.name}: expected contiguous ADR number {expected}, got {num}"
        )
    valid_adrs.add(num)

if not valid_adrs:
    errors.append("docs/adr: no ADR files matching [0-9]{4}-*.md found")

# 2. 收集需检查链接的 Markdown 文件
md_files: set[Path] = set()
for rel in [
    "AGENTS.md",
    "README.md",
    "deploy/README.md",
    "web/AGENTS.md",
    "web/README.md",
    "internal/pgtx/AGENTS.md",
    ".github/PULL_REQUEST_TEMPLATE.md",
]:
    p = ROOT / rel
    if p.is_file():
        md_files.add(p)

for p in (ROOT / "docs").rglob("*.md"):
    if p.is_file():
        md_files.add(p)

link_re = re.compile(r"(!?)\[([^\]]*)\]\(([^)]+)\)")
inline_code_re = re.compile(r"`+[^`]*`+")
fence_re = re.compile(r"^\s*([`~]{3,})")


def iter_non_fence_lines(text: str):
    in_fence = False
    fence_char = ""
    fence_len = 0
    for lno, raw_line in enumerate(text.splitlines(), 1):
        m_fence = fence_re.match(raw_line)
        if m_fence:
            marker = m_fence.group(1)
            ch, length = marker[0], len(marker)
            if not in_fence:
                in_fence = True
                fence_char, fence_len = ch, length
                continue
            elif ch == fence_char and length >= fence_len and raw_line.strip() == marker:
                in_fence = False
                fence_char, fence_len = "", 0
                continue
        if in_fence:
            continue
        yield lno, raw_line


for md in sorted(md_files):
    rel_md = md.relative_to(ROOT)
    for lno, raw_line in iter_non_fence_lines(md.read_text(encoding="utf-8")):
        cleaned = inline_code_re.sub("", raw_line)
        for m in link_re.finditer(cleaned):
            raw_target = m.group(3).strip()
            if not raw_target:
                continue
            if raw_target.startswith("<") and ">" in raw_target:
                raw_target = raw_target[1 : raw_target.index(">")].strip()
            else:
                raw_target = raw_target.split()[0]

            if raw_target.startswith(("http://", "https://", "mailto:", "#")):
                continue

            file_part = raw_target.split("#", 1)[0]
            if not file_part:
                continue

            resolved = (md.parent / file_part).resolve()
            if not resolved.exists():
                errors.append(f"{rel_md}:{lno}: broken link -> {raw_target}")


# 3. 检查目录索引完整性
def check_index(index_rel: str, entries: list[Path], label: str) -> None:
    index_path = ROOT / index_rel
    if not index_path.is_file():
        errors.append(f"{index_rel}: index file missing")
        return
    content = index_path.read_text(encoding="utf-8")
    for entry in entries:
        if entry.name not in content:
            errors.append(f"{index_rel}: missing index entry for {label}/{entry.name}")


check_index("docs/adr/README.md", adr_files, "docs/adr")
domain_files = sorted(
    f for f in (ROOT / "docs" / "domains").glob("*.md") if f.name != "README.md"
)
check_index("docs/README.md", domain_files, "docs/domains")
postmortem_files = sorted((ROOT / "docs" / "postmortems").glob("20*.md"))
check_index("docs/postmortems/README.md", postmortem_files, "docs/postmortems")

# 4a. 检查文档中的悬空 ADR NNNN 引用
adr_cluster_re = re.compile(r"ADR\s+\d{4}(?:(?:\s*[、,/]\s*|\s*(?:和|与)\s*|\s+)(?:ADR\s*)?\d{4})*")
num_re = re.compile(r"\b\d{4}\b")

for md in sorted(md_files):
    rel_md = md.relative_to(ROOT)
    for lno, line in enumerate(md.read_text(encoding="utf-8").splitlines(), 1):
        for m in adr_cluster_re.finditer(line):
            for num in num_re.findall(m.group(0)):
                if num not in valid_adrs:
                    errors.append(f"{rel_md}:{lno}: dangling reference -> ADR {num}")

# 4b. 禁止源码、配置文件、脚本与 Makefile 绑定 ADR NNNN 编号（跳过 migrations/）
code_adr_re = re.compile(r"ADR\s+\d{4}")
code_files: set[Path] = set()
for root_rel in [
    "Makefile",
    "Dockerfile",
    ".cnb.yml",
    ".env.example",
    ".gitignore",
    "config.example.yaml",
    "docker-compose.yml",
    "api/openapi.yaml",
]:
    p = ROOT / root_rel
    if p.is_file():
        code_files.add(p)

code_suffixes = {".go", ".ts", ".tsx", ".js", ".jsx", ".sh", ".py", ".yml", ".yaml"}
for base in [
    ROOT / "cmd",
    ROOT / "internal",
    ROOT / "web" / "src",
    ROOT / "scripts",
    ROOT / "deploy",
    ROOT / ".github",
]:
    if not base.exists():
        continue
    for f in base.rglob("*"):
        if f.is_file() and f.suffix in code_suffixes:
            code_files.add(f)

for f in sorted(code_files):
    rel_f = f.relative_to(ROOT)
    if rel_f.parts and rel_f.parts[0] == "migrations":
        continue
    for lno, line in enumerate(f.read_text(encoding="utf-8").splitlines(), 1):
        m = code_adr_re.search(line)
        if m:
            errors.append(
                f"{rel_f}:{lno}: code comment must explain Why inline instead of binding to {m.group(0)}"
            )

# 5. 检查 ADR 必备决策章节与篇幅上限
for adr in adr_files:
    rel_adr = adr.relative_to(ROOT)
    raw_lines = adr.read_text(encoding="utf-8").splitlines()
    if len(raw_lines) > 100:
        errors.append(f"{rel_adr}: {len(raw_lines)} lines exceeds 100-line ADR limit")
    lines = [l for _, l in iter_non_fence_lines("\n".join(raw_lines))]
    has_status = any(l.strip().startswith("- 状态：") for l in lines)
    has_background = any(l.strip().startswith("## 背景") for l in lines)
    has_outcome = any(l.strip() == "## 后果" for l in lines)
    not_doing_idx = next((i for i, l in enumerate(lines) if l.strip() == "## 不做什么"), None)
    has_not_doing_body = False
    if not_doing_idx is not None:
        for l in lines[not_doing_idx + 1 :]:
            if l.strip().startswith("## "):
                break
            if l.strip():
                has_not_doing_body = True
                break
    if not has_status:
        errors.append(f"{rel_adr}: missing '- 状态：' metadata line")
    if not has_background:
        errors.append(f"{rel_adr}: missing '## 背景...' section")
    if not_doing_idx is None or not has_not_doing_body:
        errors.append(f"{rel_adr}: missing non-empty '## 不做什么' section")
    if not has_outcome:
        errors.append(f"{rel_adr}: missing '## 后果' section")

# 6. 校验活文档反引号中的代码路径与 make <target> 锚点
living_anchor_docs: set[Path] = set()
for rel in [
    "AGENTS.md",
    "README.md",
    "deploy/README.md",
    "web/AGENTS.md",
    "web/README.md",
    "internal/pgtx/AGENTS.md",
]:
    p = ROOT / rel
    if p.is_file():
        living_anchor_docs.add(p)
for p in (ROOT / "docs").glob("*.md"):
    if p.is_file():
        living_anchor_docs.add(p)
for p in domain_files:
    living_anchor_docs.add(p)
for p in adr_files:
    living_anchor_docs.add(p)

makefile_path = ROOT / "Makefile"
makefile_targets: set[str] = set()
if makefile_path.is_file():
    makefile_targets = set(
        re.findall(r"^([a-zA-Z0-9_-]+):(?!=)", makefile_path.read_text(encoding="utf-8"), re.M)
    )

span_re = re.compile(r"(`+)([^`\n]+?)\1")
make_cmd_re = re.compile(r"(?:^|[;\s]|&&)make\s+([a-zA-Z0-9_-]+)(?=\s|$|&&|;)")
repo_path_re = re.compile(
    r"^((?:cmd|internal|web|migrations|scripts|docs|deploy|api)(?:/[a-zA-Z0-9_./-]+)?)/?$"
)

checked_anchors = 0
checked_make_targets = 0
missing_anchor_candidates: list[tuple[Path, int, str]] = []

for md in sorted(living_anchor_docs):
    rel_md = md.relative_to(ROOT)
    for lno, raw_line in iter_non_fence_lines(md.read_text(encoding="utf-8")):
        for sm in span_re.finditer(raw_line):
            code = sm.group(2).strip()
            for mm in make_cmd_re.finditer(code):
                target = mm.group(1)
                checked_make_targets += 1
                if target not in makefile_targets:
                    errors.append(f"{rel_md}:{lno}: unknown Makefile target -> make {target}")
            pm = repo_path_re.match(code)
            if pm:
                rel_target = pm.group(1)
                if any(tok in code for tok in ("*", "<", ">", "{", "}", "...", "XXXX", "NNNN")):
                    continue
                checked_anchors += 1
                if not (ROOT / rel_target).exists():
                    missing_anchor_candidates.append((rel_md, lno, rel_target))

if missing_anchor_candidates:
    ignored_paths: set[str] = set()
    if (ROOT / ".git").exists():
        proc = subprocess.run(
            ["git", "check-ignore", "--stdin"],
            input="\n".join(sorted({t for _, _, t in missing_anchor_candidates})) + "\n",
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.DEVNULL,
            check=False,
        )
        if proc.returncode in (0, 1):
            ignored_paths = {line.strip() for line in proc.stdout.splitlines() if line.strip()}
    for rel_md, lno, rel_target in missing_anchor_candidates:
        if rel_target not in ignored_paths:
            errors.append(f"{rel_md}:{lno}: missing repo path anchor -> `{rel_target}`")

# 7. 活文档新鲜度软提醒（仅 WARN，不阻断）
today = datetime.date.today()
reviewed_re = re.compile(r"<!--\s*last-reviewed:\s*(\d{4}-\d{2}-\d{2})\s*-->")
freshness_docs = [
    p
    for p in [
        ROOT / "docs" / "architecture.md",
        ROOT / "docs" / "runbook.md",
        ROOT / "deploy" / "README.md",
        *domain_files,
    ]
    if p.is_file()
]
for doc in freshness_docs:
    rel_doc = doc.relative_to(ROOT)
    head_text = "\n".join(doc.read_text(encoding="utf-8").splitlines()[:5])
    m = reviewed_re.search(head_text)
    if not m:
        warnings.append(f"doc-check WARN: {rel_doc}: missing '<!-- last-reviewed: YYYY-MM-DD -->'")
        continue
    try:
        reviewed_at = datetime.date.fromisoformat(m.group(1))
    except ValueError:
        warnings.append(f"doc-check WARN: {rel_doc}: invalid last-reviewed date '{m.group(1)}'")
        continue
    age_days = (today - reviewed_at).days
    if age_days > 90:
        warnings.append(
            f"doc-check WARN: {rel_doc}: last-reviewed {reviewed_at} is {age_days}d old (> 90d)"
        )

for w in warnings:
    print(w, file=sys.stderr)

if errors:
    for err in errors:
        print(err, file=sys.stderr)
    sys.exit(1)

print(
    f"doc-check: ok (adrs={len(adr_files)}, domains={len(domain_files)}, "
    f"postmortems={len(postmortem_files)}, md_files={len(md_files)}, code_files={len(code_files)}, "
    f"anchors={checked_anchors}, make_targets={checked_make_targets})"
)
PY
