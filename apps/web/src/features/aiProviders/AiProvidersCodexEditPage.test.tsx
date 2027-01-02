import { createElement, type ReactNode } from 'react';
import { act, create, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ProviderKeyConfig } from '@/types';

const mocks = vi.hoisted(() => ({
  t: (key: string, options?: { defaultValue?: string }) => options?.defaultValue ?? key,
  navigate: vi.fn(),
  showNotification: vi.fn(),
  fetchConfig: vi.fn(),
  updateConfigValue: vi.fn(),
  clearCache: vi.fn(),
  clientPost: vi.fn(),
  capabilities: new Set<string>(['subscription_session_headers_v1']),
  codexConfigs: [] as ProviderKeyConfig[],
  params: { index: '0' } as { index?: string },
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({ t: mocks.t }),
}));

vi.mock('react-router-dom', () => ({
  useNavigate: () => mocks.navigate,
  useLocation: () => ({ state: null }),
  useParams: () => mocks.params,
}));

vi.mock('@/hooks/useEdgeSwipeBack', () => ({
  useEdgeSwipeBack: () => ({ current: null }),
}));

vi.mock('@/hooks/useUnsavedChangesGuard', () => ({
  useUnsavedChangesGuard: () => ({
    blocker: null,
    allowNextNavigation: vi.fn(),
  }),
}));

vi.mock('@/components/common/SecondaryScreenShell', () => ({
  SecondaryScreenShell: ({ children }: { children?: ReactNode }) => createElement('div', null, children),
}));

vi.mock('@/components/common/PageTransitionLayer', () => ({
  usePageTransitionLayer: () => ({ isCurrentLayer: true }),
}));

vi.mock('@/components/providers/CoolingPolicySelect', () => ({
  CoolingPolicySelect: () => null,
}));

vi.mock('@/components/providers/hooks/useExtensionCapabilities', () => ({
  useExtensionCapabilities: () => ({
    checking: false,
    runtimeMode: 'full_web' as const,
    managerServiceAvailable: true,
    managerServiceBase: '',
    supported: true,
    writable: true,
    canWriteGroupPolicy: false,
    trialHold: false,
    readOnlyReason: '',
    serverId: 'srv-1',
    bootId: 'boot-1',
    pendingReconcileCount: 0,
    capabilities: mocks.capabilities,
    hasCapability: (key: string) => mocks.capabilities.has(key),
    allowedActions: new Set<string>(),
    hasAllowedActionsField: false,
    hasAllowedAction: () => false,
    hasGroupRoutingV1: false,
    hasGroupBindingGuardV1: false,
    hasQuotaReadV1: false,
    hasRuntimeLeaseV1: false,
    hasLeaseGuardV1: false,
    hasDiagnosticRunV1: false,
    hasDiagnosticBindingV1: false,
    hasKeyHeadersV1: false,
    response: null,
    refresh: vi.fn(),
  }),
}));

vi.mock('./providerGroupBinding', () => ({
  useProviderGroupBinding: () => ({
    availableGroups: [],
    selectedGroupIds: [],
    initialGroupIds: [],
    setSelectedGroupIds: vi.fn(),
    loading: false,
    reloading: false,
    isDirty: false,
    reloadLatestGroups: vi.fn(),
    verifyTargetCatalog: vi.fn(),
    commitBindings: vi.fn(),
  }),
}));

vi.mock('@/services/api/client', () => ({
  apiClient: {
    post: mocks.clientPost,
    getConnectionEpoch: () => 1,
  },
}));

vi.mock('@/stores/useAuthStore', () => ({
  useAuthStore: (selector?: (state: { apiBase: string; managementKey: string; connectionStatus: string }) => unknown) => {
    const state = {
      apiBase: 'http://cpa.local:8317/v0/management',
      managementKey: 'secret',
      connectionStatus: 'connected',
    };
    return selector ? selector(state) : state;
  },
}));

vi.mock('@/stores', () => ({
  useAuthStore: (selector?: (state: { apiBase: string; managementKey: string; connectionStatus: string }) => unknown) => {
    const state = {
      apiBase: 'http://cpa.local:8317/v0/management',
      managementKey: 'secret',
      connectionStatus: 'connected',
    };
    return selector ? selector(state) : state;
  },
  useConfigStore: (selector?: (state: Record<string, unknown>) => unknown) => {
    const state = {
      config: { codexApiKeys: mocks.codexConfigs },
      fetchConfig: mocks.fetchConfig,
      updateConfigValue: mocks.updateConfigValue,
      clearCache: mocks.clearCache,
    };
    return selector ? selector(state) : state;
  },
  useNotificationStore: () => ({
    showNotification: mocks.showNotification,
  }),
}));

import { AiProvidersCodexEditPage } from './AiProvidersCodexEditPage';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const renderers: ReactTestRenderer[] = [];

const flush = async () => {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
  });
};

const renderCodexPage = async () => {
  let renderer!: ReactTestRenderer;
  await act(async () => {
    renderer = create(createElement(AiProvidersCodexEditPage));
  });
  renderers.push(renderer);
  await flush();
  return renderer;
};

beforeEach(() => {
  vi.clearAllMocks();
  vi.stubGlobal('window', { addEventListener: vi.fn(), removeEventListener: vi.fn() });
  mocks.params = { index: '0' };
  mocks.capabilities = new Set(['subscription_session_headers_v1']);
  mocks.codexConfigs = [
    {
      apiKey: 'sk-codex-1',
      baseUrl: 'https://opencode.ai/inference/go/openai/v1',
      headers: {},
      models: [{ name: 'gpt-5-codex', alias: '' }],
      excludedModels: [],
    },
  ];
  mocks.fetchConfig.mockImplementation(async () => mocks.codexConfigs);
  mocks.clientPost.mockResolvedValue({ status_code: 200, body: { ok: true } });
});

afterEach(async () => {
  for (const renderer of renderers.splice(0)) {
    await act(async () => renderer.unmount());
  }
  vi.unstubAllGlobals();
});

describe('AiProvidersCodexEditPage subscription session headers & dual-stack probe (F03/F08)', () => {
  it('renders all 4 subscription session header states when capability is active and hides when inactive', async () => {
    const cases: Array<{
      headers: Record<string, string>;
      expected: 'auto' | 'static' | 'dynamic' | 'invalid';
    }> = [
      { headers: {}, expected: 'auto' },
      { headers: { 'X-OpenCode-Session': 'ses_static_codex_1' }, expected: 'static' },
      { headers: { 'x-opencode-session': '$CPA-SESSION-ID' }, expected: 'dynamic' },
      { headers: { 'X-OPENCODE-SESSION': 'null' }, expected: 'invalid' },
    ];

    for (const { headers, expected } of cases) {
      mocks.codexConfigs = [
        {
          apiKey: 'sk-codex-1',
          baseUrl: 'https://opencode.ai/inference/go/openai/v1',
          headers,
          models: [{ name: 'gpt-5-codex', alias: '' }],
          excludedModels: [],
        },
      ];
      const renderer = await renderCodexPage();
      expect(
        renderer.root.findByProps({ 'data-subscription-header-state': expected }).props[
          'data-subscription-header-name'
        ]
      ).toBe('x-opencode-session');
    }

    mocks.capabilities = new Set();
    const hiddenRenderer = await renderCodexPage();
    expect(
      hiddenRenderer.root.findAllByProps({ 'data-testid': 'subscription-session-header-notice' })
    ).toHaveLength(0);
  });

  it('sends session_probe + probe_id to v8 and preserves pre-expanded/injected probe headers on /v0/management/api-call fallback', async () => {
    mocks.codexConfigs = [
      {
        apiKey: 'sk-codex-oc',
        baseUrl: 'https://opencode.ai/inference/go/openai/v1',
        headers: {
          'X-Trace': '$CPA-SESSION-ID',
          'X-Drop': '$X-Client-Only',
        },
        models: [{ name: 'gpt-5-codex', alias: '' }],
        excludedModels: [],
      },
    ];

    // Simulate v8 returning 404 so v8FirstPost falls back to legacy /v0/management/api-call
    mocks.clientPost
      .mockRejectedValueOnce(Object.assign(new Error('Not Found'), { status: 404 }))
      .mockResolvedValueOnce({ status_code: 200, body: { id: 'resp_ok' } });

    const renderer = await renderCodexPage();
    const testButton = renderer.root.find(
      (node) => node.props.onClick && node.props.children === 'ai_providers.codex_test_button'
    );
    await act(async () => {
      await testButton.props.onClick();
    });
    await flush();

    expect(mocks.clientPost).toHaveBeenCalledTimes(2);
    const [v8Path, v8Body] = mocks.clientPost.mock.calls[0];
    const [v0Path, v0Body] = mocks.clientPost.mock.calls[1];

    expect(v8Path).toBe('/requests/api-call');
    expect(v8Body.session_probe).toBe(true);
    expect(typeof v8Body.probe_id).toBe('string');
    expect(v8Body.probe_id.length).toBeGreaterThan(0);
    expect(v8Body.url).toBe('https://opencode.ai/inference/go/openai/v1/responses');
    expect(v8Body.header['x-opencode-session']).toMatch(/^ses_[0-9a-f]{26}$/);
    expect(v8Body.header['X-Trace']).toBe(`probe-${v8Body.probe_id}`);
    expect(v8Body.header).not.toHaveProperty('X-Drop');
    expect(JSON.stringify(v8Body)).not.toContain('$CPA-SESSION-ID');

    expect(v0Path).toBe('/api-call');
    expect(v0Body.url).toBe('https://opencode.ai/inference/go/openai/v1/responses');
    expect(v0Body.header['x-opencode-session']).toBe(v8Body.header['x-opencode-session']);
    expect(v0Body.header['X-Trace']).toBe(`probe-${v8Body.probe_id}`);
    expect(v0Body.header).not.toHaveProperty('X-Drop');
    expect(JSON.stringify(v0Body)).not.toContain('$CPA-SESSION-ID');
  });
});
