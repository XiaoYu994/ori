import { Component, type ErrorInfo, type ReactNode } from 'react';
import { AlertTriangle, RefreshCw } from 'lucide-react';
import { isChunkLoadError } from '@/lib/chunk-reload';
import { cn } from '@/lib/cn';
import { CopyButton } from './CopyButton';
import { Button } from './ui/button';

interface ErrorBoundaryProps {
  children: ReactNode;
  variant?: 'page' | 'section';
  resetKey?: string;
}

interface ErrorBoundaryState {
  error: Error | null;
}

/*
  ErrorBoundary 相当于 Go HTTP 里的 recoverer 中间件：
  捕获子树渲染期抛出的未预期异常（含动态路由 chunk 加载 404），向用户展示温和中文引导并折叠原始技术详情；
  支持 section 变体配合 resetKey 保护工作台侧栏，切换路由时自动恢复。
*/
export class ErrorBoundary extends Component<ErrorBoundaryProps, ErrorBoundaryState> {
  state: ErrorBoundaryState = { error: null };

  static getDerivedStateFromError(error: Error): ErrorBoundaryState {
    return { error };
  }

  componentDidUpdate(prevProps: ErrorBoundaryProps) {
    if (this.state.error && prevProps.resetKey !== this.props.resetKey) {
      this.setState({ error: null });
    }
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error('Uncaught UI error:', error, info.componentStack);
  }

  render() {
    if (this.state.error) {
      const chunkError = isChunkLoadError(this.state.error);
      const detail = this.state.error.message || '渲染组件时发生未捕获异常。';
      const isSection = this.props.variant === 'section';
      return (
        <div
          className={cn(
            'flex items-center justify-center',
            isSection ? 'py-12' : 'min-h-screen bg-paper-dots p-6',
          )}
        >
          <div className="w-full max-w-md rounded-2xl border-[1.5px] border-ink bg-card p-6 text-center ink-shadow">
            <div className="mx-auto mb-3 flex size-12 items-center justify-center rounded-xl border-[1.25px] border-ink bg-red-50 text-stamp-red">
              {chunkError ? <RefreshCw className="size-5" /> : <AlertTriangle className="size-5" />}
            </div>
            <h1 className="text-lg font-bold text-ink">
              {chunkError ? '应用已发布新版本' : '页面加载遇到了点小波折'}
            </h1>
            <p className="mt-1.5 text-sm leading-relaxed text-ink-secondary">
              {chunkError
                ? '当前页面资源已更新，刷新页面加载最新版本即可恢复使用。'
                : '界面渲染时出现意外中断，你可以重试渲染或刷新页面恢复工作。'}
            </p>
            <details className="mt-4 rounded-xl border border-border-soft bg-paper-warm/70 p-3 text-left">
              <summary className="cursor-pointer text-xs font-medium text-ink-secondary select-none">
                查看技术详情
              </summary>
              <div className="mt-2 flex items-start justify-between gap-2">
                <code className="break-all font-mono text-[11px] text-ink-secondary">{detail}</code>
                <CopyButton value={detail} label="复制错误详情" toastMessage="已复制错误详情" />
              </div>
            </details>
            <div className="mt-5 flex justify-center gap-2">
              {!chunkError && (
                <Button variant="outline" onClick={() => this.setState({ error: null })}>
                  重试渲染
                </Button>
              )}
              <Button variant="highlight" onClick={() => window.location.reload()}>
                {chunkError ? '立即刷新' : '刷新页面'}
              </Button>
            </div>
          </div>
        </div>
      );
    }

    return this.props.children;
  }
}
