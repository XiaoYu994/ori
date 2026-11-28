# 0034. 分层 URL 风控漏斗（规则 + 威胁情报 + 净文本 + AI 研判）与死信治理

- 状态：Accepted
- 日期：2026-11-27
- 相关：`0020`, `0029`, `0032`, `0035`；消费流程与安全边界见 [jobs-integrations.md](../domains/jobs-integrations.md)

## 决策总览

| 决策点 | 结论 |
| --- | --- |
| 分层漏斗 | 保持 `risk.Scanner` 接口不变，构建 **L0 本地规则 → L1 可选 Google Safe Browsing → L2 `safehttp` 防 SSRF 抓取与 HTML 净文本提取 → L3 可选 OpenAI 兼容 LLM 语义研判** 责任链 |
| AI 防腐与防注入 | 将 `LLMJudge` 正交拆为 `PolicyProvider`（随二进制嵌入并带内容哈希版本）、`PromptAssembler`（代码锁死 `<untrusted_page_data>` 防注入与 JSON Schema）和 `ChatModel`（OpenAI 兼容防腐层） |
| 缓存规则指纹 | `VerdictCache` 将启用的规则、模型、策略版本哈希混入缓存键（不含密钥），改配置重启后自动失效 |
| 死信与外部错误分流 | 载荷损坏入 `dead`；私网/禁端口/超跳/外部站点重试耗尽不可达记 `ori_risk_scans_total` 后返回 `job.Skip`，避免误触 `OriJobsDead` 告警；上游 429 按 `Retry-After` 退避、审核拦截 `filtered` 与低置信度结果均 fail-open 不误封 |

## 背景与备选方案

1. **为什么 L2 要先抽取 HTML 净文本而不直接把原 HTML 塞进 LLM**：网页 `<head>` 常含数十 KiB 内联 CSS/JS 挤占正文窗口，不仅浪费 token、放大 Prompt 注入风险，还容易触发模型网关内容审核误拦。流式过滤 `<script>`/`<style>` 等标签并跳过二进制流后，只把标题、描述与前 `4 KiB` 纯净文本交给规则与模型。
2. **为什么不引入无头浏览器或 LangChainGo / Eino 等重型 AI 框架**：无头浏览器在后台 worker 中资源占用与安全隔离成本远高于当前收益；仅需一次结构化 JSON 分类调用时，几十行标准库 HTTP 防腐层比绑定复杂编排框架更轻盈、更易测。
3. **为什么不立即建提示词运维后台表**：先通过 `PolicyProvider` 与 `ChatModel` 接口留缝（配合 AI 网关平替上游模型），待真正需要运行期在线灰度编辑提示词时再扩展 `DBPolicyProvider`。

## 不做什么

1. **不引入 Headless Chrome、重型 AI 编排框架、图片/PDF OCR，或运行期读磁盘提示词文件**。
2. **不放开 LLM 自主联网工具**：模型绝不直接抓取租户 URL，只能分析经 `safehttp` 防护抓回并脱壳的净文本。
3. **不对存量活跃短链做后台周期重扫**；也不在 LLM 被上游审核拒答（`filtered`）或低置信度时自动封禁或写入安全缓存。

## 后果

- 未配任何外部 Key 时零成本退化为 L0+L2 本地安全抓取；配置 GSB / AI 网关后平滑激活分层语义研判；外部目标站点不可达不再污染死信队列。
