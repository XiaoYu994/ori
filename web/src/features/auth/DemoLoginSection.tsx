import { useState } from 'react';
import { Loader2, Sparkles, UserCheck } from 'lucide-react';
import { ErrorAlert } from '@/components/ErrorAlert';
import { Badge } from '@/components/ui/badge';
import { getErrorMessage } from '@/lib/api-client';
import { cn } from '@/lib/cn';
import { type DemoPersonaDescriptor, type DemoRole, useDemoLogin } from './api';

const DEFAULT_DEMO_PERSONAS: ReadonlyArray<DemoPersonaDescriptor> = [
  {
    role: 'owner',
    email: 'demo-owner@ori.local',
    name: '林折羽 (Owner)',
    description: '组织所有者：全部管理权限，含成员、密钥、Webhook 与解散',
  },
  {
    role: 'admin',
    email: 'demo-admin@ori.local',
    name: '陈墨 (Admin)',
    description: '组织管理员：管理短链、标签、成员、密钥与审计日志',
  },
  {
    role: 'member',
    email: 'demo-member@ori.local',
    name: '苏青 (Member)',
    description: '普通成员：创建和编辑短链与标签、查看统计概览',
  },
];

const ROLE_BADGE_CLASS: Record<DemoRole, string> = {
  owner: 'bg-hl-yellow/80 text-ink',
  admin: 'bg-hl-sky/75 text-ink',
  member: 'bg-hl-mint/75 text-ink',
};

const ROLE_LABEL: Record<DemoRole, string> = {
  owner: 'Owner',
  admin: 'Admin',
  member: 'Member',
};

interface DemoLoginSectionProps {
  loginUrl?: string;
  personas?: DemoPersonaDescriptor[];
  onLoggedIn: () => void;
}

export function DemoLoginSection({ loginUrl, personas, onLoggedIn }: DemoLoginSectionProps) {
  const demoLogin = useDemoLogin();
  const [pendingRole, setPendingRole] = useState<DemoRole | null>(null);
  const items = personas && personas.length > 0 ? personas : DEFAULT_DEMO_PERSONAS;

  async function handleDemoLogin(role: DemoRole) {
    setPendingRole(role);
    try {
      await demoLogin.mutateAsync({ url: loginUrl, role });
      onLoggedIn();
    } catch {
      // 错误通过 demoLogin.error 展示给用户。
    } finally {
      setPendingRole(null);
    }
  }

  return (
    <section
      aria-label="体验演示账号"
      className="space-y-3 rounded-xl border-[1.25px] border-ink bg-paper-warm/90 p-3.5"
    >
      <div className="flex items-center justify-between gap-2">
        <div className="flex items-center gap-1.5 text-sm font-semibold text-ink">
          <Sparkles className="size-4 shrink-0" />
          <span>体验演示账号</span>
        </div>
        <Badge variant="outline" className="bg-hl-yellow/60 text-xs font-medium text-ink">
          一键免密体验
        </Badge>
      </div>

      {demoLogin.isError && (
        <ErrorAlert
          compact
          message={`演示登录失败：${getErrorMessage(demoLogin.error)}`}
          error={demoLogin.error}
        />
      )}

      <div className="space-y-2">
        {items.map((persona) => {
          const isThisPending = demoLogin.isPending && pendingRole === persona.role;
          return (
            <button
              key={persona.role}
              type="button"
              disabled={demoLogin.isPending}
              onClick={() => void handleDemoLogin(persona.role)}
              className={cn(
                'flex w-full cursor-pointer items-start justify-between gap-2.5 rounded-lg border-[1.25px] border-ink/85 bg-card px-3 py-2.5 text-left transition-colors ink-pressable hover:border-ink hover:bg-hl-yellow/30 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ink disabled:cursor-not-allowed disabled:opacity-60',
              )}
            >
              <div className="min-w-0 flex-1 space-y-0.5">
                <div className="flex flex-wrap items-center gap-2">
                  <Badge
                    variant="outline"
                    className={cn('text-xs font-semibold', ROLE_BADGE_CLASS[persona.role])}
                  >
                    {ROLE_LABEL[persona.role]}
                  </Badge>
                  <span className="truncate text-sm font-semibold text-ink">{persona.name}</span>
                </div>
                {persona.description && (
                  <p className="text-xs leading-relaxed text-ink-secondary">
                    {persona.description}
                  </p>
                )}
              </div>
              <span className="mt-0.5 inline-flex shrink-0 items-center gap-1 text-xs font-semibold text-ink">
                {isThisPending ? (
                  <Loader2 className="size-3.5 animate-spin" />
                ) : (
                  <UserCheck className="size-3.5" />
                )}
                <span>{isThisPending ? '登录中' : '进入'}</span>
              </span>
            </button>
          );
        })}
      </div>
    </section>
  );
}
