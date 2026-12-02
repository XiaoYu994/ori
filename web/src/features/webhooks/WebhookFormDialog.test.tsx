import { useState } from 'react';
import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import type { WebhookSubscription } from './api';
import { WebhookFormDialog } from './WebhookFormDialog';

describe('WebhookFormDialog (Zod + field errors + non-idempotent secret endpoint)', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('binds server details.field onto URL input and does not send Idempotency-Key', async () => {
    const user = userEvent.setup();
    let seenHeaders: Record<string, string> = {};

    vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      expect(String(input)).toBe(ENDPOINTS.webhooks.listCreate);
      seenHeaders = (init?.headers ?? {}) as Record<string, string>;
      return jsonResponse(
        {
          code: 'INVALID_WEBHOOK_URL',
          message: 'invalid webhook url',
          details: { field: 'url' },
        },
        400,
      );
    });

    function Harness() {
      const [open, setOpen] = useState(true);
      return (
        <WebhookFormDialog
          orgId={1}
          open={open}
          editing={null}
          onOpenChange={setOpen}
          onCreated={vi.fn()}
        />
      );
    }

    renderWithOrg(<Harness />, { orgId: 1, role: 'owner' });

    const urlInput = await screen.findByLabelText('接收通知地址');
    await user.type(urlInput, 'https://127.0.0.1/hook');
    await user.click(screen.getByRole('button', { name: '确认创建' }));

    await waitFor(() => {
      expect(urlInput).toHaveAttribute('aria-invalid', 'true');
    });
    expect(await screen.findByRole('alert')).toHaveTextContent('禁止内网');
    expect(seenHeaders['Idempotency-Key']).toBeUndefined();

    // 脏表单取消触发 ConfirmDialog
    await user.click(screen.getByRole('button', { name: '取消' }));
    expect(await screen.findByText('放弃未保存的更改？')).toBeInTheDocument();
  });

  it('includes link.restored and sends only changed fields on edit, skipping PATCH when unchanged', async () => {
    const user = userEvent.setup();
    const editingSub: WebhookSubscription = {
      id: 7,
      url: 'https://hooks.example.com/ori',
      description: 'Prod Hook',
      events: ['link.created', 'link.updated'],
      secret_prefix: 'whsec_123456',
      enabled: true,
      consecutive_failures: 0,
      created_at: '2026-12-01T00:00:00Z',
      updated_at: '2026-12-01T00:00:00Z',
    };

    const patchBodies: Array<Record<string, unknown>> = [];
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
      expect(String(input)).toBe(ENDPOINTS.webhooks.detail(7));
      expect(init?.method).toBe('PATCH');
      patchBodies.push(JSON.parse(String(init?.body ?? '{}')) as Record<string, unknown>);
      return jsonResponse({
        ...editingSub,
        events: ['link.created', 'link.updated', 'link.restored'],
      });
    });

    const onOpenChangeUnchanged = vi.fn();
    const { unmount } = renderWithOrg(
      <WebhookFormDialog
        orgId={1}
        open={true}
        editing={editingSub}
        onOpenChange={onOpenChangeUnchanged}
        onCreated={vi.fn()}
      />,
      { orgId: 1, role: 'owner' },
    );

    expect(await screen.findByText('link.restored')).toBeInTheDocument();
    expect(screen.getByText(/标题、标签/)).toBeInTheDocument();

    // 未做实际变更直接保存时，不发 PATCH 直接关闭。
    await user.click(screen.getByRole('button', { name: '保存修改' }));
    await waitFor(() => {
      expect(onOpenChangeUnchanged).toHaveBeenCalledWith(false);
    });
    expect(fetchSpy).not.toHaveBeenCalled();

    unmount();

    // 仅勾选 link.restored 时，PATCH body 只包含 events 字段。
    const onOpenChangeChanged = vi.fn();
    renderWithOrg(
      <WebhookFormDialog
        orgId={1}
        open={true}
        editing={editingSub}
        onOpenChange={onOpenChangeChanged}
        onCreated={vi.fn()}
      />,
      { orgId: 1, role: 'owner' },
    );

    const restoredCheckbox = await screen.findByRole('checkbox', { name: /link\.restored/ });
    await user.click(restoredCheckbox);
    await user.click(screen.getByRole('button', { name: '保存修改' }));

    await waitFor(() => {
      expect(onOpenChangeChanged).toHaveBeenCalledWith(false);
    });
    expect(patchBodies).toEqual([{ events: ['link.created', 'link.updated', 'link.restored'] }]);
  });
});
