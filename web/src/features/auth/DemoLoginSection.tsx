import { useState } from 'react';
import { ArrowRight, Loader2 } from 'lucide-react';
import { ErrorAlert } from '@/components/ErrorAlert';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { type DemoPersonaDescriptor, type DemoRole, useDemoLogin } from './api';

const DEFAULT_DEMO_PERSONAS: ReadonlyArray<DemoPersonaDescriptor> = [
  {
    role: 'owner',
    email: 'demo-owner@ori.local',
    name: '林折羽',
    description: '完整体验短链管理、59 天统计看板、成员权限、API Key 与审计日志',
  },
  {
    role: 'admin',
    email: 'demo-admin@ori.local',
    name: '陈墨',
    description: '体验团队协作视角：短链与标签管理、成员协作、API Key 与审计日志',
  },
  {
    role: 'member',
    email: 'demo-member@ori.local',
    name: '苏青',
    description: '体验受限成员视角：创建编辑短链、管理标签与查看统计概览',
  },
];

const ROLE_META: Record<
  DemoRole,
  {
    label: string;
    dotClass: string;
    sandboxDescription: string;
  }
> = {
  owner: {
    label: '所有者',
    dotClass: 'bg-hl-yellow',
    sandboxDescription: '体验全部模块：短链与标签管理、59 天统计看板、API Key 与审计',
  },
  admin: {
    label: '管理员',
    dotClass: 'bg-hl-peach',
    sandboxDescription: '体验团队管理：短链与标签、成员权限、API Key 与审计日志',
  },
  member: {
    label: '成员',
    dotClass: 'bg-hl-mint',
    sandboxDescription: '体验普通成员：创建与编辑短链、管理标签、查看统计概览',
  },
};

function stripRoleSuffix(rawName: string): string {
  const cleaned = rawName.replace(/\s*\((?:owner|admin|member)\)\s*$/i, '').trim();
  return cleaned || rawName.trim();
}

interface DemoLoginSectionProps {
  loginUrl?: string;
  personas?: DemoPersonaDescriptor[];
  allowedHosts?: string[];
  onLoggedIn: () => void;
}

export function DemoLoginSection({
  loginUrl,
  personas,
  allowedHosts,
  onLoggedIn,
}: DemoLoginSectionProps) {
  const demoLogin = useDemoLogin();
  const items = personas && personas.length > 0 ? personas : DEFAULT_DEMO_PERSONAS;
  const [selectedRole, setSelectedRole] = useState<DemoRole>(() => items[0]?.role ?? 'owner');

  const activePersona = items.find((p) => p.role === selectedRole) ?? items[0];
  if (!activePersona) {
    return null;
  }
  const activeMeta = ROLE_META[activePersona.role];
  const activeName = stripRoleSuffix(activePersona.name);
  const isSandboxed = Boolean(allowedHosts && allowedHosts.length > 0);
  const activeDescription = isSandboxed
    ? activeMeta.sandboxDescription
    : activePersona.description || activeMeta.sandboxDescription;

  async function handleEnterDemo() {
    if (!activePersona) return;
    try {
      await demoLogin.mutateAsync({ url: loginUrl, role: activePersona.role });
      onLoggedIn();
    } catch {
      // 错误通过 demoLogin.error 展示给用户。
    }
  }

  return (
    <section aria-label="体验演示账号" className="space-y-3.5">
      <div className="flex items-center justify-between gap-2">
        <span className="text-xs font-medium text-ink-secondary">选择体验身份</span>
        <span className="text-xs text-muted-foreground">免注册一键进入</span>
      </div>

      {demoLogin.isError && (
        <ErrorAlert
          compact
          message={`演示登录失败：${getErrorMessage(demoLogin.error)}`}
          error={demoLogin.error}
        />
      )}

      <div
        role="radiogroup"
        aria-label="演示身份列表"
        className="grid grid-cols-1 gap-2 sm:grid-cols-3"
      >
        {items.map((persona) => {
          const meta = ROLE_META[persona.role];
          const displayName = stripRoleSuffix(persona.name);
          const selected = persona.role === activePersona.role;
          return (
            <button
              key={persona.role}
              type="button"
              role="radio"
              aria-checked={selected}
              disabled={demoLogin.isPending}
              onClick={() => setSelectedRole(persona.role)}
              className={cn(
                'flex min-w-0 cursor-pointer flex-col items-start gap-0.5 rounded-lg px-3 py-2 text-left transition-all focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink disabled:cursor-not-allowed disabled:opacity-60',
                selected
                  ? 'border-[1.5px] border-ink bg-hl-yellow/45 text-ink ink-shadow-sm'
                  : 'border-[1.25px] border-ink/25 bg-paper-warm/45 text-ink-secondary hover:border-ink/60 hover:bg-paper-warm hover:text-ink',
              )}
            >
              <span className="flex items-center gap-1.5 text-xs font-semibold text-ink">
                <span
                  aria-hidden="true"
                  className={cn('size-2 shrink-0 rounded-full border border-ink/80', meta.dotClass)}
                />
                <span>{meta.label}</span>
              </span>
              <span className="w-full truncate text-xs text-ink-secondary">{displayName}</span>
            </button>
          );
        })}
      </div>

      <p className="rounded-lg bg-paper-warm/80 px-3 py-2 text-xs leading-relaxed text-ink-secondary">
        {activeDescription}
      </p>

      <button
        type="button"
        disabled={demoLogin.isPending}
        onClick={() => void handleEnterDemo()}
        className="inline-flex h-11 w-full cursor-pointer items-center justify-center gap-2 rounded-lg border-[1.5px] border-ink bg-hl-yellow px-4 text-sm font-semibold text-ink ink-shadow-sm ink-pressable hover:bg-[#fde047] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink focus-visible:ring-offset-2 focus-visible:ring-offset-paper disabled:cursor-not-allowed disabled:opacity-60"
      >
        {demoLogin.isPending ? (
          <>
            <Loader2 className="size-4 animate-spin" />
            <span>正在进入演示工作台…</span>
          </>
        ) : (
          <>
            <span>{`以「${activeName} · ${activeMeta.label}」进入工作台`}</span>
            <ArrowRight className="size-4 shrink-0" />
          </>
        )}
      </button>

      {isSandboxed && (
        <p className="text-center text-xs text-muted-foreground">
          {`沙盒开放 ${allowedHosts?.length ?? 0} 个示例白名单站点 · 数据定期自动重置`}
        </p>
      )}
    </section>
  );
}
