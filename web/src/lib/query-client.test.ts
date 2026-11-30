import { describe, expect, it, vi } from 'vitest';
import { APIError } from './api-client';
import { createQueryClient } from './query-client';

describe('createQueryClient', () => {
  it('invokes onOrgAccessDenied for org access 403/ORG_NOT_FOUND and skips CSRF/email-mismatch 403', async () => {
    const onOrgAccessDenied = vi.fn();
    const qc = createQueryClient({ onOrgAccessDenied });

    const ignoredErrors = [
      new APIError(403, 'csrf rejected', { code: 'CSRF_REJECTED' }),
      new APIError(403, 'invitation email mismatch', { code: 'INVITATION_EMAIL_MISMATCH' }),
    ];
    for (const err of ignoredErrors) {
      await expect(
        qc.fetchQuery({
          queryKey: ['ignored', err.code],
          queryFn: () => Promise.reject(err),
        }),
      ).rejects.toThrow(APIError);
    }
    expect(onOrgAccessDenied).not.toHaveBeenCalled();

    const triggerErrors = [
      new APIError(404, 'org not found', { code: 'ORG_NOT_FOUND' }),
      new APIError(403, 'forbidden', { code: 'FORBIDDEN' }),
      new APIError(403, 'member forbidden', { code: 'MEMBER_FORBIDDEN' }),
    ];
    for (const err of triggerErrors) {
      await expect(
        qc.fetchQuery({
          queryKey: ['trigger', err.status, err.code],
          queryFn: () => Promise.reject(err),
        }),
      ).rejects.toThrow(APIError);
    }
    expect(onOrgAccessDenied).toHaveBeenCalledTimes(triggerErrors.length);
  });
});
