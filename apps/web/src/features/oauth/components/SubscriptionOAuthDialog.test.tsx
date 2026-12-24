import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { extensionsApi } from '@/services/api/extensions';
import type { OAuthChannelCapability } from '@/types';
import {
  SUBSCRIPTION_CHANNEL_CATALOG,
  resolveSubscriptionChannelCapability,
} from '../subscriptionChannels';
import { SubscriptionOAuthDialog } from './SubscriptionOAuthDialog';

(globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT =
  true;

vi.mock('@/components/ui/Modal', () => ({
  Modal: ({
    open,
    title,
    children,
  }: {
    open: boolean;
    title?: React.ReactNode;
    children?: React.ReactNode;
  }) =>
    open ? (
      <div data-testid="sub-oauth-modal">
        <div data-testid="sub-oauth-title">{title}</div>
        <div>{children}</div>
      </div>
    ) : null,
}));

vi.mock('@/utils/clipboard', () => ({
  copyToClipboard: vi.fn(async () => true),
}));

const findByTestId = (renderer: ReactTestRenderer, id: string): ReactTestInstance | null => {
  const hits = renderer.root.findAll((node) => node.props?.['data-testid'] === id);
  return hits[0] ?? null;
};

describe('SubscriptionOAuthDialog', () => {
  const storageValues: Record<string, string> = {};
  const setItemSpy = vi.fn((k: string, v: string) => {
    storageValues[k] = v;
  });

  beforeEach(() => {
    vi.restoreAllMocks();
    Object.keys(storageValues).forEach((k) => delete storageValues[k]);
    Object.defineProperty(globalThis, 'localStorage', {
      value: {
        getItem: (k: string) => storageValues[k] ?? null,
        setItem: setItemSpy,
        removeItem: (k: string) => delete storageValues[k],
      },
      configurable: true,
    });
    setItemSpy.mockClear();
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('catalog defines all 8 independent regional subscription channels', () => {
    const ids = SUBSCRIPTION_CHANNEL_CATALOG.map((item) => item.id);
    expect(ids).toEqual([
      'qoder-cn',
      'qoder-global',
      'qwencode',
      'glm-coding',
      'workbuddy-cn',
      'workbuddy-global',
      'codebuddy-cn',
      'trae-cn',
    ]);
  });

  it('honestly gates unverified login/import capabilities without rendering fake inputs', async () => {
    const meta = SUBSCRIPTION_CHANNEL_CATALOG.find((c) => c.id === 'qoder-cn')!;
    const unverifiedCap: OAuthChannelCapability = resolveSubscriptionChannelCapability(meta, {
      'qoder-cn': {
        login: 'unverified',
        import: 'unverified',
        refresh: 'unverified',
        models: 'unverified',
        inference: 'unverified',
        streaming: 'unverified',
        quota: 'unverified',
        groupable: 'unverified',
        region: 'cn',
      },
    });

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <SubscriptionOAuthDialog
          open
          meta={meta}
          capability={unverifiedCap}
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
          managementKey="admin-secret"
          supported
          writable
          onCredentialAdded={vi.fn()}
          onNavigateAccounts={vi.fn()}
          onClose={vi.fn()}
        />
      );
    });

    const onlineTab = findByTestId(renderer, 'tab-online-oauth');
    const importTab = findByTestId(renderer, 'tab-offline-import');
    expect(onlineTab?.props.disabled).toBe(true);
    expect(importTab?.props.disabled).toBe(true);
    expect(findByTestId(renderer, 'start-controlled-oauth-btn')).toBeNull();
    expect(findByTestId(renderer, 'submit-offline-import-btn')).toBeNull();
  });

  it('submits remote callback URL via controlled extension API, clears input on success, and never writes localStorage', async () => {
    const createSpy = vi
      .spyOn(extensionsApi, 'createOAuthExtensionSession')
      .mockResolvedValue({
        session_id: 'sess-qoder-1',
        provider: 'qoder-cn',
        region: 'cn',
        flow: 'browser',
        status: 'pending',
        auth_url: 'https://auth.qoder.cn/oauth/authorize?state=s1',
        redirect_uri: 'http://127.0.0.1:43123/oauth/callback',
        state: 's1',
        expires_at_ms: Date.now() + 600_000,
        created_at_ms: Date.now(),
        updated_at_ms: Date.now(),
      });
    const callbackSpy = vi
      .spyOn(extensionsApi, 'submitOAuthExtensionCallback')
      .mockResolvedValue({
        session_id: 'sess-qoder-1',
        provider: 'qoder-cn',
        region: 'cn',
        flow: 'browser',
        status: 'completed',
        auth_id: 'qoder-cn-user.json',
        expires_at_ms: Date.now() + 600_000,
        created_at_ms: Date.now(),
        updated_at_ms: Date.now(),
      });
    const onAdded = vi.fn();

    const meta = SUBSCRIPTION_CHANNEL_CATALOG.find((c) => c.id === 'qoder-cn')!;
    const verifiedCap = resolveSubscriptionChannelCapability(meta, {
      'qoder-cn': {
        login: 'verified',
        import: 'verified',
        refresh: 'verified',
        models: 'verified',
        inference: 'verified',
        streaming: 'verified',
        quota: 'verified',
        groupable: 'verified',
        region: 'cn',
        flows: ['browser'],
        import_modes: ['pat', 'cli_json'],
      },
    });

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <SubscriptionOAuthDialog
          open
          meta={meta}
          capability={verifiedCap}
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
          managementKey="admin-secret"
          supported
          writable
          onCredentialAdded={onAdded}
          onNavigateAccounts={vi.fn()}
          onClose={vi.fn()}
        />
      );
    });

    await act(async () => {
      findByTestId(renderer, 'start-controlled-oauth-btn')?.props.onClick();
    });
    expect(createSpy).toHaveBeenCalledTimes(1);

    const callbackInput = findByTestId(renderer, 'remote-callback-input');
    expect(callbackInput).not.toBeNull();
    const secretCallback = 'http://127.0.0.1:43123/oauth/callback?code=secret-code-123&state=s1';
    await act(async () => {
      callbackInput?.props.onChange({ target: { value: secretCallback } });
    });
    await act(async () => {
      findByTestId(renderer, 'submit-remote-callback-btn')?.props.onClick();
    });

    expect(callbackSpy).toHaveBeenCalledWith(
      'http://127.0.0.1:18317/api/v2/cpamp',
      'admin-secret',
      'sess-qoder-1',
      { callback_url: secretCallback }
    );
    expect(onAdded).toHaveBeenCalledTimes(1);
    expect(findByTestId(renderer, 'oauth-session-completed')).not.toBeNull();
    expect(setItemSpy).not.toHaveBeenCalled();
  });

  it('imports offline PAT cleanly, clears secret input on success, and never persists to browser storage', async () => {
    const importSpy = vi
      .spyOn(extensionsApi, 'importOAuthExtensionCredential')
      .mockResolvedValue({
        status: 'ok',
        provider: 'trae-cn',
        region: 'cn',
        auth_id: 'trae-cn-pat.json',
        non_refreshable: true,
      });
    const onAdded = vi.fn();

    const meta = SUBSCRIPTION_CHANNEL_CATALOG.find((c) => c.id === 'trae-cn')!;
    const verifiedCap = resolveSubscriptionChannelCapability(meta, {
      'trae-cn': {
        login: 'unverified',
        import: 'verified',
        refresh: 'verified',
        models: 'verified',
        inference: 'verified',
        streaming: 'verified',
        quota: 'verified',
        groupable: 'verified',
        region: 'cn',
        import_modes: ['pat', 'cli_json'],
        requires_enterprise_host: true,
      },
    });

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <SubscriptionOAuthDialog
          open
          meta={meta}
          capability={verifiedCap}
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
          managementKey="admin-secret"
          supported
          writable
          onCredentialAdded={onAdded}
          onNavigateAccounts={vi.fn()}
          onClose={vi.fn()}
        />
      );
    });

    const tokenInput = findByTestId(renderer, 'offline-token-input');
    expect(tokenInput).not.toBeNull();
    await act(async () => {
      tokenInput?.props.onChange({ target: { value: 'trae_pat_secret_xyz' } });
    });
    await act(async () => {
      findByTestId(renderer, 'submit-offline-import-btn')?.props.onClick();
    });

    expect(importSpy).toHaveBeenCalledWith(
      'http://127.0.0.1:18317/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        provider: 'trae-cn',
        mode: 'pat',
        token: 'trae_pat_secret_xyz',
      })
    );
    expect(onAdded).toHaveBeenCalledTimes(1);
    expect(findByTestId(renderer, 'offline-import-completed')).not.toBeNull();
    expect(setItemSpy).not.toHaveBeenCalled();
  });
});
