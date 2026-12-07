import { useState } from 'react';
import { Bot } from 'lucide-react';
import { CopyButton } from '@/components/CopyButton';
import { Badge } from '@/components/ui/badge';
import { cn } from '@/lib/cn';
import { ENDPOINTS } from '@/lib/endpoints';

export function buildRemoteMCPEndpoint(origin: string): string {
  return `${origin.replace(/\/+$/, '')}${ENDPOINTS.mcp}`;
}

export function buildRemoteMCPConfig(origin: string, tokenExpr: string): string {
  return JSON.stringify(
    {
      mcpServers: {
        ori: {
          type: 'http',
          url: buildRemoteMCPEndpoint(origin),
          headers: {
            Authorization: `Bearer ${tokenExpr}`,
          },
        },
      },
    },
    null,
    2,
  );
}

export function buildStdioMCPConfig(origin: string, tokenExpr: string): string {
  return JSON.stringify(
    {
      mcpServers: {
        ori: {
          command: '/usr/local/bin/ori-mcp',
          args: ['--timeout', '15s'],
          env: {
            ORI_API_URL: origin.replace(/\/+$/, ''),
            ORI_API_KEY: tokenExpr,
          },
        },
      },
    },
    null,
    2,
  );
}

type MCPTransportTab = 'remote' | 'stdio';

export function MCPSetupCard() {
  const [tab, setTab] = useState<MCPTransportTab>('remote');
  const origin = window.location.origin;
  const endpoint = buildRemoteMCPEndpoint(origin);
  const snippet =
    tab === 'remote'
      ? buildRemoteMCPConfig(origin, '$ORI_API_KEY')
      : buildStdioMCPConfig(origin, '$ORI_API_KEY');

  return (
    <section className="ink-box overflow-hidden bg-card">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-border-soft bg-paper-warm/45 px-4 py-3">
        <div className="flex flex-wrap items-center gap-2">
          <Bot className="size-4 text-ink" />
          <h2 className="text-sm font-bold text-ink">AI Agent / MCP 接入</h2>
          <Badge variant="secondary" className="font-mono text-xs">
            Streamable HTTP
          </Badge>
        </div>

        <div role="tablist" aria-label="MCP 接入方式" className="flex items-center gap-1">
          {(
            [
              { id: 'remote', label: '远程 HTTP（推荐）' },
              { id: 'stdio', label: '本地 stdio' },
            ] as const
          ).map((item) => (
            <button
              key={item.id}
              type="button"
              role="tab"
              aria-selected={tab === item.id}
              onClick={() => setTab(item.id)}
              className={cn(
                'rounded-lg px-2.5 py-1 text-xs font-medium transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink',
                tab === item.id
                  ? 'hl-swipe-yellow font-bold text-ink'
                  : 'text-ink-secondary hover:bg-paper-warm hover:text-ink',
              )}
            >
              {item.label}
            </button>
          ))}
        </div>
      </div>

      <div className="space-y-3 p-4 text-xs">
        <p className="text-ink-secondary">
          {tab === 'remote'
            ? '零本地安装：将下方远程 MCP 地址与组织 API Key 填入 Claude、Cursor、Antigravity 等客户端即可直接调用短链管理与点击分析工具（支持最新 2026-07-28 及 2025-11-25 无状态 Streamable HTTP 协议）。'
            : '若偏好本机子进程拉起，可编译 ori-mcp 二进制并通过标准输入输出接入，同样复用组织 API Key 权限白名单。'}
        </p>

        {tab === 'remote' && (
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-ink/25 bg-paper-warm/50 px-3 py-2">
            <div className="min-w-0 flex-1">
              <span className="text-muted-foreground">远程 MCP 地址：</span>
              <code
                data-testid="remote-mcp-endpoint"
                className="break-all font-mono font-semibold text-ink"
              >
                {endpoint}
              </code>
            </div>
            <CopyButton value={endpoint} label="复制 MCP 地址" toastMessage="已复制远程 MCP 地址" />
          </div>
        )}

        <div className="overflow-hidden rounded-xl border-[1.25px] border-ink bg-ink text-primary-foreground">
          <div className="flex flex-wrap items-center justify-between gap-2 border-b border-white/15 px-3 py-2 text-xs text-white/80">
            <span className="font-mono">
              {tab === 'remote' ? 'mcp_config.json（远程 HTTP）' : 'mcp_config.json（本地 stdio）'}
            </span>
            <CopyButton
              value={snippet}
              variant="pill"
              label="复制 MCP 配置"
              toastMessage="已复制 MCP 配置片段"
              fallbackMessage="剪贴板不可用，请从下方配置框手动复制"
              className="h-6 border-white/30 bg-white/10 text-white hover:bg-white/20 hover:text-white"
            />
          </div>
          <pre
            data-testid="mcp-setup-snippet"
            className="overflow-x-auto p-3 font-mono text-xs leading-relaxed text-amber-100"
          >
            {snippet}
          </pre>
        </div>

        <div className="flex flex-wrap items-center gap-x-2 gap-y-1 text-muted-foreground">
          <span>开放能力：6 个工具（短链增查改、单链统计、组织概览）+ 1 个只读资源</span>
          <span className="text-ink/30">·</span>
          <span>
            所需权限：<code className="font-mono text-ink-secondary">links:read</code> /{' '}
            <code className="font-mono text-ink-secondary">links:write</code> /{' '}
            <code className="font-mono text-ink-secondary">stats:read</code>
          </span>
        </div>
      </div>
    </section>
  );
}
