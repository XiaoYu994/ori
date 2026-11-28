import { render, screen } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { TooltipProvider } from '@/components/ui/tooltip';
import { ErrorBoundary } from './ErrorBoundary';

function Boom({ message }: { message: string }): null {
  throw new Error(message);
}

describe('ErrorBoundary', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('shows friendly upgrade prompt when dynamic route chunk fails to load', () => {
    vi.spyOn(console, 'error').mockImplementation(() => {});

    render(
      <TooltipProvider>
        <ErrorBoundary>
          <Boom message="Failed to fetch dynamically imported module: https://example.com/assets/LinksPage-abc.js" />
        </ErrorBoundary>
      </TooltipProvider>,
    );

    expect(screen.getByRole('heading', { name: '应用已发布新版本' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '立即刷新' })).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /重试/ })).not.toBeInTheDocument();
  });

  it('shows generic fallback UI for ordinary render exceptions', () => {
    vi.spyOn(console, 'error').mockImplementation(() => {});

    render(
      <TooltipProvider>
        <ErrorBoundary>
          <Boom message="unexpected null pointer" />
        </ErrorBoundary>
      </TooltipProvider>,
    );

    expect(screen.getByRole('heading', { name: '页面加载遇到了点小波折' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '刷新页面' })).toBeInTheDocument();
    expect(screen.getByRole('button', { name: '重试渲染' })).toBeInTheDocument();
  });
});
