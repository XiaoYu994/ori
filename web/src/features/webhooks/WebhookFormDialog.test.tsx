import { useState } from 'react';
import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { ENDPOINTS } from '@/lib/endpoints';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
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
});
