import { ArrowLeft, Home } from 'lucide-react';
import { useLocation, useNavigate, useParams } from 'react-router';
import { BrandLogo } from '@/components/BrandLogo';
import { Button } from '@/components/ui/button';
import { Card, CardContent } from '@/components/ui/card';
import { useDocumentTitle } from '@/lib/use-document-title';
import { routes } from './routes';

interface NotFoundPageProps {
  embedded?: boolean;
}

/*
  风格 1 退件明信片主视觉：
  大号等宽 404（中间 0 化为斜贴齿孔邮票）配温柔回旋打圈的折纸纸飞机，
  与登录页保持一致的纸墨手绘 + 荧光笔语言。
*/
function LostPlaneIllustration() {
  return (
    <div
      aria-hidden="true"
      className="flex items-center justify-between gap-4 rounded-xl border border-dashed border-ink/30 bg-paper px-5 py-4 select-none"
    >
      <div className="flex items-baseline gap-1">
        <span className="font-mono text-5xl font-bold leading-none tracking-tight tabular-nums text-ink">
          4
        </span>
        <span className="relative -mx-0.5 inline-flex size-11 -rotate-6 items-center justify-center align-middle">
          <svg viewBox="0 0 40 40" className="absolute inset-0 size-full" fill="none">
            <path
              d="M4 2H9A2.2 2.2 0 0 0 13 2H18A2.2 2.2 0 0 0 22 2H27A2.2 2.2 0 0 0 31 2H36A2 2 0 0 1 38 4V9A2.2 2.2 0 0 0 38 13V18A2.2 2.2 0 0 0 38 22V27A2.2 2.2 0 0 0 38 31V36A2 2 0 0 1 36 38H31A2.2 2.2 0 0 0 27 38H22A2.2 2.2 0 0 0 18 38H13A2.2 2.2 0 0 0 9 38H4A2 2 0 0 1 2 36V31A2.2 2.2 0 0 0 2 27V22A2.2 2.2 0 0 0 2 18V13A2.2 2.2 0 0 0 2 9V4A2 2 0 0 1 4 2Z"
              fill="#FFFFFF"
              stroke="#1F1E1B"
              strokeWidth="1.4"
            />
          </svg>
          <span className="relative z-10 flex size-7 items-center justify-center rounded-[2px] border border-ink/80 bg-hl-peach/55 font-mono text-lg font-bold tabular-nums text-ink">
            0
          </span>
        </span>
        <span className="font-mono text-5xl font-bold leading-none tracking-tight tabular-nums text-ink">
          4
        </span>
      </div>

      <svg viewBox="0 0 165 88" className="h-[74px] w-[148px] shrink-0" fill="none">
        <path
          className="ori-dash-flow"
          d="M8 70C42 74 72 56 68 38C64 22 42 26 46 42C50 58 92 52 118 30"
          stroke="#1F1E1B"
          strokeOpacity="0.52"
          strokeWidth="1.6"
          strokeDasharray="4 5"
          strokeLinecap="round"
        />
        <g className="ori-plane-float">
          <path
            d="M154 14L114 26L128 34L133 48L154 14Z"
            fill="#FEF08A"
            stroke="#1F1E1B"
            strokeWidth="1.8"
            strokeLinejoin="round"
          />
          <path d="M154 14L128 34" stroke="#1F1E1B" strokeWidth="1.5" strokeLinecap="round" />
          <path d="M128 34L138 40" stroke="#1F1E1B" strokeWidth="1.2" strokeLinecap="round" />
        </g>
        <path
          d="M104 14C104 10 110 10 110 14C110 16.5 107 17 107 19.5"
          stroke="#1F1E1B"
          strokeWidth="1.6"
          strokeLinecap="round"
        />
        <circle cx="107" cy="23" r="1" fill="#1F1E1B" />
      </svg>
    </div>
  );
}

/*
  控制台 404 页面：
  - 顶层未匹配路径以独立居中明信片展示；
  - 组织壳层内未匹配子路径（embedded=true）保留左侧导航栏，可直接点选导航或一键回到短链管理。
*/
export function NotFoundPage({ embedded = false }: NotFoundPageProps) {
  useDocumentTitle('页面未找到');
  const location = useLocation();
  const navigate = useNavigate();
  const { orgId } = useParams();

  const parsedOrgId = Number(orgId);
  const hasValidOrg = embedded && Number.isInteger(parsedOrgId) && parsedOrgId > 0;
  const homeTarget = hasValidOrg ? routes.orgLinks(parsedOrgId) : routes.root();
  const homeLabel = hasValidOrg ? '返回短链管理' : '返回工作台';
  const requestedPath = `${location.pathname}${location.search}`;

  function handleGoBack() {
    // 浏览器新标签直达时 React Router history idx 为 0，此时回退无目标，直接回到安全首页。
    const state = window.history.state as { idx?: unknown } | null;
    if (state && typeof state.idx === 'number' && state.idx === 0) {
      void navigate(homeTarget, { replace: true });
      return;
    }
    void navigate(-1);
  }

  const card = (
    <Card className="ori-card-enter overflow-hidden border-[1.5px] border-ink ink-shadow">
      <div className="hachure-amber h-1.5 w-full border-b border-ink" aria-hidden="true" />
      <CardContent className="space-y-5 p-6">
        <div className="flex items-start justify-between gap-3">
          <h1 className="text-xl font-bold tracking-tight text-ink">
            <span className="ori-hl-brush">找不到这个页面</span>
          </h1>
          <span
            aria-hidden="true"
            className="ori-stamp-land shrink-0 select-none rounded-md border-[1.5px] border-dashed border-ink/80 bg-hl-peach/30 px-2 py-1 font-mono text-xs font-bold tracking-wide text-ink"
          >
            RETURN · 404
          </span>
        </div>

        <LostPlaneIllustration />

        <div className="space-y-2.5">
          <p className="text-sm text-ink-secondary">该地址不存在或已失效。</p>
          <div className="flex items-center justify-between gap-3 rounded-lg border border-border-soft bg-paper-warm/75 px-3 py-2 text-xs">
            <span className="shrink-0 text-muted-foreground">请求路径</span>
            <code className="min-w-0 truncate font-mono font-medium text-ink" title={requestedPath}>
              {requestedPath}
            </code>
          </div>
        </div>

        <div className="grid grid-cols-1 gap-2.5 pt-1 sm:grid-cols-2">
          <Button
            variant="highlight"
            size="lg"
            className="w-full min-w-0 font-semibold"
            onClick={() => void navigate(homeTarget)}
          >
            <Home className="size-4" />
            {homeLabel}
          </Button>
          <Button
            variant="outline"
            size="lg"
            className="w-full min-w-0 ink-pressable"
            onClick={handleGoBack}
          >
            <ArrowLeft className="size-4" />
            返回上一页
          </Button>
        </div>
      </CardContent>
    </Card>
  );

  if (embedded) {
    return (
      <div className="flex min-h-[60vh] items-center justify-center py-6">
        <div className="w-full max-w-[440px]">{card}</div>
      </div>
    );
  }

  return (
    <div className="flex min-h-screen flex-col items-center justify-center bg-paper-dots px-4 py-10 sm:px-6">
      <div className="w-full max-w-[440px] space-y-4">
        <div className="ori-fade-up flex items-center justify-between px-0.5">
          <BrandLogo size="sm" />
          <span className="text-xs font-medium text-muted-foreground">短链工作台</span>
        </div>
        {card}
        <p className="ori-fade-up text-center text-xs text-muted-foreground">
          Ori · 折羽短链工作台
        </p>
      </div>
    </div>
  );
}
