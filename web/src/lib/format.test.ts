import { afterEach, describe, expect, it, vi } from 'vitest';
import { copyToClipboard } from './format';

describe('copyToClipboard', () => {
  const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');
  const originalExecCommand = Object.getOwnPropertyDescriptor(document, 'execCommand');

  afterEach(() => {
    vi.restoreAllMocks();
    if (originalClipboard) {
      Object.defineProperty(navigator, 'clipboard', originalClipboard);
    } else {
      Reflect.deleteProperty(navigator, 'clipboard');
    }
    if (originalExecCommand) {
      Object.defineProperty(document, 'execCommand', originalExecCommand);
    } else {
      Reflect.deleteProperty(document, 'execCommand');
    }
    document.body.innerHTML = '';
  });

  it('uses navigator.clipboard.writeText when available without falling back to execCommand', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    const execCommand = vi.fn().mockReturnValue(true);
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText },
    });
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      value: execCommand,
    });

    await expect(copyToClipboard('http://oril.ink/r/AbC123xy')).resolves.toBe(true);
    expect(writeText).toHaveBeenCalledWith('http://oril.ink/r/AbC123xy');
    expect(execCommand).not.toHaveBeenCalled();
  });

  it('falls back to execCommand in insecure HTTP contexts and cleans up the temporary textarea', async () => {
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: undefined,
    });
    let capturedValue = '';
    const execCommand = vi.fn().mockImplementation((cmd: string) => {
      const ta = document.querySelector('textarea');
      capturedValue = ta?.value ?? '';
      return cmd === 'copy' && Boolean(ta);
    });
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      value: execCommand,
    });

    const trigger = document.createElement('button');
    document.body.appendChild(trigger);
    trigger.focus();

    await expect(copyToClipboard('http://oril.ink/r/AbC123xy')).resolves.toBe(true);
    expect(execCommand).toHaveBeenCalledWith('copy');
    expect(capturedValue).toBe('http://oril.ink/r/AbC123xy');
    expect(document.querySelector('textarea')).toBeNull();
    expect(document.activeElement).toBe(trigger);
  });

  it('mounts the fallback textarea inside an active dialog so Radix focus traps do not steal focus', async () => {
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: { writeText: vi.fn().mockRejectedValue(new Error('not allowed')) },
    });
    let insideDialog = false;
    const execCommand = vi.fn().mockImplementation(() => {
      const ta = document.querySelector('textarea');
      insideDialog = Boolean(ta?.closest('[role="dialog"]'));
      return true;
    });
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      value: execCommand,
    });

    const dialog = document.createElement('div');
    dialog.setAttribute('role', 'dialog');
    const copyBtn = document.createElement('button');
    dialog.appendChild(copyBtn);
    document.body.appendChild(dialog);
    copyBtn.focus();

    await expect(copyToClipboard('orik_secret_token')).resolves.toBe(true);
    expect(insideDialog).toBe(true);
    expect(dialog.querySelector('textarea')).toBeNull();
    expect(document.activeElement).toBe(copyBtn);
  });

  it('returns false when both Clipboard API and execCommand are unavailable or fail', async () => {
    Object.defineProperty(navigator, 'clipboard', {
      configurable: true,
      value: undefined,
    });
    Object.defineProperty(document, 'execCommand', {
      configurable: true,
      value: vi.fn().mockReturnValue(false),
    });

    await expect(copyToClipboard('http://oril.ink/r/AbC123xy')).resolves.toBe(false);
    expect(document.querySelector('textarea')).toBeNull();
  });
});
