import { useState } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse } from '@/test/test-utils';
import { CreateOrgDialog } from './CreateOrgDialog';

function renderCreateOrgDialog() {
  const queryClient = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: false } },
  });
  const onCreated = vi.fn();

  function Harness() {
    const [open, setOpen] = useState(true);
    return (
      <>
        <button type="button" onClick={() => setOpen(true)}>
          重新打开
        </button>
        <CreateOrgDialog open={open} onOpenChange={setOpen} onCreated={onCreated} />
      </>
    );
  }

  return {
    onCreated,
    ...render(
      <QueryClientProvider client={queryClient}>
        <Harness />
      </QueryClientProvider>,
    ),
  };
}

describe('CreateOrgDialog (Zod + RHF + Idempotency-Key)', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('validates UTF-8 byte length with Zod without calling API', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch');
    renderCreateOrgDialog();

    await user.click(screen.getByRole('button', { name: '创建组织' }));
    expect(await screen.findByText('请输入组织名称')).toBeInTheDocument();

    const input = screen.getByLabelText('组织名称');
    await user.type(input, '中'.repeat(34));
    await user.click(screen.getByRole('button', { name: '创建组织' }));
    expect(await screen.findByText('组织名称过长，请精简后再试')).toBeInTheDocument();
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('maps server details.field inline and reuses/rotates draft Idempotency-Key cleanly', async () => {
    const user = userEvent.setup();
    const seenKeys: string[] = [];
    let attempt = 0;

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      expect(String(input)).toBe(ENDPOINTS.orgs.listCreate);
      const headers = (init?.headers ?? {}) as Record<string, string>;
      seenKeys.push(headers['Idempotency-Key'] ?? '');
      attempt += 1;

      if (attempt === 1) {
        return jsonResponse({ code: 'INTERNAL_ERROR', message: 'internal error' }, 500);
      }
      if (attempt === 2) {
        return jsonResponse(
          {
            code: 'INVALID_ORG_NAME',
            message: 'invalid organization name',
            details: { field: 'name' },
          },
          400,
        );
      }
      return jsonResponse(
        { id: 12, name: 'Beta Org', role: 'owner', created_at: '2026-11-28T10:00:00Z' },
        201,
      );
    });

    const { onCreated } = renderCreateOrgDialog();
    const input = screen.getByLabelText('组织名称');
    await user.type(input, 'Acme');

    // 1. 首次提交 500，再次点击不变内容重试，Idempotency-Key 必须复用同一把键。
    await user.click(screen.getByRole('button', { name: '创建组织' }));
    expect(await screen.findByText('服务暂时不可用，请稍后重试')).toBeInTheDocument();

    await user.click(screen.getByRole('button', { name: '创建组织' }));
    await waitFor(() => {
      expect(input).toHaveAttribute('aria-invalid', 'true');
    });
    expect(await screen.findByRole('alert')).toHaveTextContent(
      '组织名称不能为空且不能超过 100 字节',
    );
    expect(seenKeys[0]).toBeTruthy();
    expect(seenKeys[1]).toBe(seenKeys[0]);

    // 2. 修改内容后提交，Idempotency-Key 自动轮换。
    await user.clear(input);
    await user.type(input, 'Beta Org');
    await user.click(screen.getByRole('button', { name: '创建组织' }));

    await waitFor(() => {
      expect(onCreated).toHaveBeenCalledWith(expect.objectContaining({ id: 12, name: 'Beta Org' }));
    });
    expect(seenKeys[2]).toBeTruthy();
    expect(seenKeys[2]).not.toBe(seenKeys[0]);
  });

  it('prompts ConfirmDialog when closing with unsaved input', async () => {
    const user = userEvent.setup();
    renderCreateOrgDialog();

    const input = screen.getByLabelText('组织名称');
    await user.type(input, 'Unsaved Org');
    await user.click(screen.getByRole('button', { name: '取消' }));

    expect(await screen.findByText('放弃未保存的更改？')).toBeInTheDocument();
    await user.click(screen.getByRole('button', { name: '继续编辑' }));
    expect(screen.getByLabelText('组织名称')).toHaveValue('Unsaved Org');

    await user.click(screen.getByRole('button', { name: '取消' }));
    await user.click(await screen.findByRole('button', { name: '确认放弃' }));
    await waitFor(() => {
      expect(screen.queryByLabelText('组织名称')).not.toBeInTheDocument();
    });
  });
});
