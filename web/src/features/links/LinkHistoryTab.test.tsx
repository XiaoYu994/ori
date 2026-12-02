import { screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { jsonResponse, renderWithOrg } from '@/test/test-utils';
import { LinkHistoryTab } from './LinkHistoryTab';

describe('LinkHistoryTab', () => {
  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('offers the 7 single-link actions without link.bulk_import and filters queries', async () => {
    const user = userEvent.setup();
    const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input) => {
      const parsed = new URL(String(input), 'http://localhost');
      if (parsed.pathname === '/api/v1/audit-logs') {
        return jsonResponse({ items: [] });
      }
      throw new Error(`unexpected fetch: ${String(input)}`);
    });

    renderWithOrg(
      <LinkHistoryTab
        orgId={1}
        orgName="Acme"
        orgRole="owner"
        code="AbC12345"
        auditAllowed={true}
      />,
      { orgId: 1, role: 'owner' },
    );

    await waitFor(() => {
      expect(fetchSpy).toHaveBeenCalledTimes(1);
    });

    await user.click(screen.getByRole('combobox', { name: '筛选短链操作' }));
    expect(screen.queryByRole('option', { name: 'CSV 批量导入' })).not.toBeInTheDocument();
    for (const label of [
      '创建短链',
      '修改短链',
      '删除短链',
      '恢复短链',
      '彻底删除短链',
      '封禁短链',
      '解封短链',
    ]) {
      expect(screen.getByRole('option', { name: label })).toBeInTheDocument();
    }

    await user.click(screen.getByRole('option', { name: '恢复短链' }));
    await waitFor(() => {
      expect(
        fetchSpy.mock.calls.some(([input]) => {
          const params = new URL(String(input), 'http://localhost').searchParams;
          return (
            params.get('target_type') === 'link' &&
            params.get('target_id') === 'AbC12345' &&
            params.get('action') === 'link.restore'
          );
        }),
      ).toBe(true);
    });
  });
});
