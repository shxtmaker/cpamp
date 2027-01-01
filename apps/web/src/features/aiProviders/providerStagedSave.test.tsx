import { createElement, type ReactElement, type ReactNode } from 'react';
import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  GeminiKeyConfig,
  GroupPolicyResponse,
  OpenAIProviderConfig,
  ProviderKeyConfig,
} from '@/types';
import {
  ProviderGroupBindingConflictError,
  applyGroupMembershipDelta,
  commitProviderGroupBindingsWithRebase,
  computeGroupMembershipDelta,
  detectConcurrentGroupPolicyConflict,
} from './providerGroupBinding';

const mocks = vi.hoisted(() => ({
  params: { index: '0' } as Record<string, string | undefined>,
  auth: {
    apiBase: 'https://panel.example',
    managementKey: 'admin-secret',
    connectionStatus: 'connected',
  },
  activeOutletMode: 'openai' as 'openai' | 'claude',
  outletContext: { current: null as Record<string, unknown> | null },
  navigate: vi.fn(),
  allowNextNavigation: vi.fn(),
  showNotification: vi.fn(),
  updateConfigValue: vi.fn(),
  clearCache: vi.fn(),
  fetchConfig: vi.fn(),
  config: {
    openaiCompatibility: [] as OpenAIProviderConfig[],
    claudeApiKeys: [] as ProviderKeyConfig[],
    geminiApiKeys: [] as GeminiKeyConfig[],
    codexApiKeys: [] as ProviderKeyConfig[],
    vertexApiKeys: [] as ProviderKeyConfig[],
  },
  providersApi: {
    getOpenAIProviders: vi.fn(),
    createOpenAIProvider: vi.fn(),
    updateOpenAIProvider: vi.fn(),
    createClaudeConfig: vi.fn(),
    updateClaudeConfig: vi.fn(),
    getGeminiKeys: vi.fn(),
    createGeminiKey: vi.fn(),
    updateGeminiKey: vi.fn(),
    getCodexConfigs: vi.fn(),
    createCodexConfig: vi.fn(),
    updateCodexConfig: vi.fn(),
    getVertexConfigs: vi.fn(),
    createVertexConfig: vi.fn(),
    updateVertexConfig: vi.fn(),
  },
  readBackClaudeConfigAfterSave: vi.fn(),
  extensionsApi: {
    getGroupPolicy: vi.fn(),
    getRoutingTargets: vi.fn(),
    saveGroupPolicy: vi.fn(),
    getDirectCpaGroupPolicy: vi.fn(),
    getDirectCpaRoutingTargets: vi.fn(),
    saveDirectCpaGroupPolicy: vi.fn(),
  },
  extensionCaps: {
    runtimeMode: 'full_web' as 'full_web' | 'panel_lite',
    managerServiceAvailable: true,
    managerServiceBase: 'https://panel.example/api/v2/cpamp',
    hasGroupRoutingV1: true,
    hasGroupBindingGuardV1: true,
    hasKeyHeadersV1: false,
    writable: true,
    canWriteGroupPolicy: true,
    trialHold: false,
    serverId: 'srv-1',
    bootId: 'boot-1',
    connectionEpoch: 4,
    connectionEpochStr: '4',
    response: {
      status: 'ok',
      supported: true,
      writable: true,
      server_id: 'srv-1',
      boot_id: 'boot-1',
      connection_epoch: 4,
      connection_epoch_str: '4',
      capabilities: ['group_routing_v1', 'group_binding_guard_v1'],
      allowed_actions: ['group_write'],
    },
  },
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: { defaultValue?: string }) => options?.defaultValue ?? key,
  }),
}));

vi.mock('react-router-dom', () => ({
  Outlet: (props: { context?: unknown }) => {
    mocks.outletContext.current = (props.context ?? null) as Record<string, unknown> | null;
    return mocks.activeOutletMode === 'openai'
      ? createElement(AiProvidersOpenAIEditPage)
      : createElement(AiProvidersClaudeEditPage);
  },
  useNavigate: () => mocks.navigate,
  useLocation: () => ({ pathname: '/ai-providers/test', state: null }),
  useParams: () => mocks.params,
  useOutletContext: () => mocks.outletContext.current,
}));

vi.mock('@/hooks/useEdgeSwipeBack', () => ({
  useEdgeSwipeBack: () => ({ current: null }),
}));

vi.mock('@/hooks/useUnsavedChangesGuard', () => ({
  useUnsavedChangesGuard: () => ({
    allowNextNavigation: mocks.allowNextNavigation,
    blocker: null,
  }),
}));

vi.mock('@/components/providers/hooks/useExtensionCapabilities', () => ({
  useExtensionCapabilities: () => mocks.extensionCaps,
}));

vi.mock('@/components/common/SecondaryScreenShell', () => ({
  SecondaryScreenShell: ({
    children,
    floatingAction,
  }: {
    children?: ReactNode;
    floatingAction?: ReactNode;
  }) => createElement('div', { 'data-testid': 'shell' }, children, floatingAction),
}));

vi.mock('@/components/ui/Modal', () => ({
  Modal: () => null,
}));

vi.mock('@/services/api/extensions', () => ({
  extensionsApi: mocks.extensionsApi,
}));

vi.mock('@/services/api', () => ({
  providersApi: mocks.providersApi,
  readBackClaudeConfigAfterSave: mocks.readBackClaudeConfigAfterSave,
  verifyClaudeFingerprintInRawConfig: () => 'confirmed',
  modelsApi: {
    fetchGeminiModelsViaApiCall: vi.fn(async () => []),
    fetchV1ModelsViaApiCall: vi.fn(async () => []),
    buildGeminiModelsEndpoint: () => 'https://gemini.example/v1beta/models',
    buildV1ModelsEndpoint: () => 'https://codex.example/v1/models',
  },
  apiCallApi: { request: vi.fn(async () => ({ statusCode: 200 })) },
  getApiCallErrorDetails: () => '',
  getApiCallErrorMessage: () => '',
}));

vi.mock('@/services/api/client', () => ({
  apiClient: { getConnectionEpoch: () => 1 },
  createScopedApiRequestConfig: () => undefined,
}));

vi.mock('@/stores/useAuthStore', () => ({
  useAuthStore: (selector: (state: Record<string, unknown>) => unknown) => selector(mocks.auth),
}));

vi.mock('@/stores', async () => {
  const openaiDraft = await import('@/stores/useOpenAIEditDraftStore');
  const claudeDraft = await import('@/stores/useClaudeEditDraftStore');
  return {
    useAuthStore: (selector: (state: Record<string, unknown>) => unknown) => selector(mocks.auth),
    useConfigStore: (selector: (state: Record<string, unknown>) => unknown) =>
      selector({
        config: mocks.config,
        fetchConfig: mocks.fetchConfig,
        updateConfigValue: mocks.updateConfigValue,
        clearCache: mocks.clearCache,
        isCacheValid: () => true,
      }),
    useNotificationStore: () => ({
      showNotification: mocks.showNotification,
      showConfirmation: vi.fn(),
    }),
    useOpenAIEditDraftStore: openaiDraft.useOpenAIEditDraftStore,
    useClaudeEditDraftStore: claudeDraft.useClaudeEditDraftStore,
  };
});

import { AiProvidersOpenAIEditLayout } from './AiProvidersOpenAIEditLayout';
import { AiProvidersOpenAIEditPage } from './AiProvidersOpenAIEditPage';
import { AiProvidersClaudeEditLayout } from './AiProvidersClaudeEditLayout';
import { AiProvidersClaudeEditPage } from './AiProvidersClaudeEditPage';
import { AiProvidersGeminiEditPage } from './AiProvidersGeminiEditPage';
import { AiProvidersCodexEditPage } from './AiProvidersCodexEditPage';
import { AiProvidersVertexEditPage } from './AiProvidersVertexEditPage';
import { useOpenAIEditDraftStore } from '@/stores/useOpenAIEditDraftStore';
import { useClaudeEditDraftStore } from '@/stores/useClaudeEditDraftStore';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const makePolicy = (overrides?: Partial<GroupPolicyResponse>): GroupPolicyResponse => {
  const appliedRev = overrides?.applied_rev ?? 10;
  const connectionEpoch = overrides?.connection_epoch ?? 4;
  return {
    status: 'ok',
    server_id: 'srv-1',
    boot_id: 'boot-1',
    connection_epoch: connectionEpoch,
    connection_epoch_str: overrides?.connection_epoch_str ?? String(connectionEpoch),
    applied_rev: appliedRev,
    applied_rev_str: overrides?.applied_rev_str ?? String(appliedRev),
    etag: '"etag-10"',
    'provider-groups': [
      {
        id: 'primary',
        name: 'Primary',
        enabled: true,
        strategy: 'round-robin',
        'fallback-groups': ['backup'],
        members: [
          { kind: 'provider', id: 'p_north', weight: 1, enabled: true },
          { kind: 'key', id: 'p_north', weight: 1, enabled: true },
        ],
      },
      {
        id: 'backup',
        name: 'Backup',
        enabled: true,
        strategy: 'round-robin',
        'fallback-groups': [],
        members: [{ kind: 'provider', id: 'p_other', weight: 1, enabled: true }],
      },
    ],
    'group-routing': {
      enabled: true,
      'max-attempts': 3,
      'reserve-backup-attempt': true,
      'allow-group-prefix': true,
      'default-group': 'primary',
      'unbound-policy': 'default',
    },
    ...overrides,
  };
};

const makeTargets = (
  extraTargets: Array<{
    target_kind: 'provider' | 'key';
    target_id: string;
    static_id: string;
    provider: string;
    display_name?: string;
    binding_rev?: string;
  }> = []
) => ({
  status: 'ok' as const,
  server_id: 'srv-1',
  boot_id: 'boot-1',
  connection_epoch: 4,
  connection_epoch_str: '4',
  applied_rev: 10,
  targets: [
    {
      target_id: 'p_north',
      static_id: 'p_north',
      target_kind: 'provider' as const,
      provider: 'openai-compatibility',
      display_name: 'North',
      binding_rev: 'rev-openai-north',
      disabled: false,
      available: true,
    },
    {
      target_id: 'p_north',
      static_id: 'p_north',
      target_kind: 'key' as const,
      provider: 'claude',
      display_name: 'North',
      binding_rev: 'rev-claude-north',
      disabled: false,
      available: true,
    },
    {
      target_id: 'p_north',
      static_id: 'p_north',
      target_kind: 'key' as const,
      provider: 'gemini',
      display_name: 'North',
      binding_rev: 'rev-gemini-north',
      disabled: false,
      available: true,
    },
    {
      target_id: 'p_north',
      static_id: 'p_north',
      target_kind: 'key' as const,
      provider: 'codex',
      display_name: 'North',
      binding_rev: 'rev-codex-north',
      disabled: false,
      available: true,
    },
    {
      target_id: 'p_north',
      static_id: 'p_north',
      target_kind: 'key' as const,
      provider: 'vertex',
      display_name: 'North',
      binding_rev: 'rev-vertex-north',
      disabled: false,
      available: true,
    },
    ...extraTargets.map((item) => ({
      display_name: item.display_name ?? item.static_id,
      binding_rev: item.binding_rev ?? `rev-${item.static_id}`,
      disabled: false,
      available: true,
      ...item,
    })),
  ],
});

const flush = async () => {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
  });
};

const extractText = (node: ReactTestInstance): string =>
  node.children
    .map((child) =>
      typeof child === 'string' || typeof child === 'number' ? String(child) : extractText(child)
    )
    .join(' ');

const findButtonByText = (root: ReactTestInstance, label: string): ReactTestInstance => {
  const match = root
    .findAllByType('button')
    .find((btn) => extractText(btn).includes(label));
  if (!match) {
    throw new Error(`Button containing "${label}" not found`);
  }
  return match;
};

const findGroupCheckbox = (root: ReactTestInstance, ariaLabel: string): ReactTestInstance => {
  const field = root.findByProps({ 'data-testid': 'provider-group-binding-field' });
  const input = field
    .findAllByType('input')
    .find((node) => node.props.type === 'checkbox' && node.props['aria-label'] === ariaLabel);
  if (!input) {
    throw new Error(`Group checkbox "${ariaLabel}" not found`);
  }
  return input;
};

describe('F06 providerGroupBinding delta merge & concurrent conflict detection', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it('merges only delta onto fresh snapshot, preserving concurrent unrelated provider additions and fresh If-Match', async () => {
    const initialPolicy = makePolicy({ etag: '"etag-10"', applied_rev: 10 });
    const freshPolicy = makePolicy({
      etag: '"etag-11-after-step1"',
      applied_rev: 11,
      'provider-groups': [
        {
          ...initialPolicy['provider-groups'][0],
          members: [
            { kind: 'provider', id: 'p_north', weight: 1, enabled: true },
            { kind: 'provider', id: 'p_concurrent_third_party', weight: 2, enabled: true },
          ],
        },
        initialPolicy['provider-groups'][1],
      ],
    });
    mocks.extensionsApi.getRoutingTargets.mockResolvedValue(makeTargets());
    mocks.extensionsApi.getGroupPolicy.mockResolvedValueOnce(freshPolicy);
    mocks.extensionsApi.saveGroupPolicy.mockResolvedValueOnce({
      ...freshPolicy,
      etag: '"etag-12"',
      applied_rev: 12,
    });

    const delta = computeGroupMembershipDelta(['primary'], ['backup']);
    expect(delta).toEqual({ addedGroupIds: ['backup'], removedGroupIds: ['primary'] });

    await commitProviderGroupBindingsWithRebase({
      managerServiceBase: 'https://panel.example/api/v2/cpamp',
      managementKey: 'admin-secret',
      initialPolicy,
      initialGroupIds: ['primary'],
      selectedGroupIds: ['backup'],
      staticId: 'p_north',
      expectedBindingRev: 'rev-openai-north',
      providerName: 'North',
    });

    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        etag: '"etag-11-after-step1"',
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_connection_epoch: 4,
        expected_applied_rev: 11,
        'provider-groups': [
          expect.objectContaining({
            id: 'primary',
            // p_north removed, p_concurrent_third_party preserved!
            members: [{ kind: 'provider', id: 'p_concurrent_third_party', weight: 2, enabled: true }],
          }),
          expect.objectContaining({
            id: 'backup',
            // p_other preserved, p_north added!
            members: [
              { kind: 'provider', id: 'p_other', weight: 1, enabled: true },
              { kind: 'provider', id: 'p_north', weight: 1, enabled: true },
            ],
          }),
        ],
      }),
      undefined
    );
  });

  it('detects concurrent target membership edit, group list edit, and missing ETag without calling PUT', async () => {
    const initialPolicy = makePolicy({ etag: '"etag-10"', applied_rev: 10 });

    // 1. Third party concurrently moved p_north to backup
    const targetModifiedPolicy = makePolicy({
      etag: '"etag-11"',
      applied_rev: 11,
      'provider-groups': [
        { ...initialPolicy['provider-groups'][0], members: [] },
        {
          ...initialPolicy['provider-groups'][1],
          members: [
            { kind: 'provider', id: 'p_other', weight: 1, enabled: true },
            { kind: 'provider', id: 'p_north', weight: 1, enabled: true },
          ],
        },
      ],
    });
    expect(
      detectConcurrentGroupPolicyConflict({
        initialPolicy,
        freshPolicy: targetModifiedPolicy,
        initialGroupIds: ['primary'],
        targetIdentities: ['p_north'],
        addedGroupIds: ['backup'],
      })?.reason
    ).toBe('target_membership_changed');

    // 2. Third party added a new group to the group list
    const groupListModifiedPolicy = makePolicy({
      etag: '"etag-11"',
      applied_rev: 11,
      'provider-groups': [
        ...initialPolicy['provider-groups'],
        { id: 'canary', name: 'Canary', enabled: true, members: [] },
      ],
    });
    expect(
      detectConcurrentGroupPolicyConflict({
        initialPolicy,
        freshPolicy: groupListModifiedPolicy,
        initialGroupIds: ['primary'],
        targetIdentities: ['p_north'],
        addedGroupIds: ['backup'],
      })?.reason
    ).toBe('group_list_changed');

    // 3. Missing strong ETag must be rejected (never drop If-Match)
    const missingEtagPolicy = makePolicy({ etag: '', applied_rev: 11 });
    mocks.extensionsApi.getRoutingTargets.mockResolvedValueOnce(makeTargets());
    mocks.extensionsApi.getGroupPolicy.mockResolvedValueOnce(missingEtagPolicy);
    await expect(
      commitProviderGroupBindingsWithRebase({
        managerServiceBase: 'https://panel.example/api/v2/cpamp',
        managementKey: 'admin-secret',
        initialPolicy,
        initialGroupIds: ['primary'],
        selectedGroupIds: ['backup'],
        staticId: 'p_north',
        expectedBindingRev: 'rev-openai-north',
      })
    ).rejects.toBeInstanceOf(ProviderGroupBindingConflictError);
    expect(mocks.extensionsApi.saveGroupPolicy).not.toHaveBeenCalled();

    // 4. Legacy fallback-name membership removed cleanly on delta apply
    const legacyGroups = applyGroupMembershipDelta({
      freshGroups: [
        {
          id: 'primary',
          enabled: true,
          members: [{ kind: 'provider', id: 'North', weight: 1, enabled: true }],
        },
      ],
      staticId: 'p_north_new',
      targetIdentities: ['North'],
      addedGroupIds: [],
      removedGroupIds: ['primary'],
    });
    expect(legacyGroups[0].members).toEqual([]);
  });
});

describe('F06 five-page staged provider + group save orchestrator', () => {
  const mountedRenderers: ReactTestRenderer[] = [];

  beforeEach(() => {
    vi.resetAllMocks();
    vi.stubGlobal('window', { addEventListener: vi.fn(), removeEventListener: vi.fn() });
    useOpenAIEditDraftStore.setState({ drafts: {}, refCounts: {} });
    useClaudeEditDraftStore.setState({ drafts: {}, refCounts: {} });

    mocks.params = { index: '0' };
    mocks.auth = {
      apiBase: 'https://panel.example',
      managementKey: 'admin-secret',
      connectionStatus: 'connected',
    };
    mocks.activeOutletMode = 'openai';
    mocks.outletContext.current = null;
    mocks.extensionCaps = {
      runtimeMode: 'full_web',
      managerServiceAvailable: true,
      managerServiceBase: 'https://panel.example/api/v2/cpamp',
      hasGroupRoutingV1: true,
      hasGroupBindingGuardV1: true,
      hasKeyHeadersV1: false,
      writable: true,
      canWriteGroupPolicy: true,
      trialHold: false,
      serverId: 'srv-1',
      bootId: 'boot-1',
      connectionEpoch: 4,
      connectionEpochStr: '4',
      response: {
        status: 'ok',
        supported: true,
        writable: true,
        server_id: 'srv-1',
        boot_id: 'boot-1',
        connection_epoch: 4,
        connection_epoch_str: '4',
        capabilities: ['group_routing_v1', 'group_binding_guard_v1'],
        allowed_actions: ['group_write'],
      },
    };

    const existingOpenAI: OpenAIProviderConfig = {
      id: 'p_north',
      name: 'North',
      baseUrl: 'https://one.example/v1',
      apiKeyEntries: [{ apiKey: 'sk-1' }],
      models: [{ name: 'gpt-4o' }],
    };
    const existingKeyProvider: ProviderKeyConfig = {
      id: 'p_north',
      name: 'North',
      apiKey: 'key-1',
      baseUrl: 'https://one.example',
      headers: {},
      models: [],
      excludedModels: [],
    };
    const existingGemini: GeminiKeyConfig = {
      id: 'p_north',
      name: 'North',
      apiKey: 'gem-1',
      baseUrl: 'https://one.example',
      headers: {},
      models: [],
      excludedModels: [],
    };

    mocks.config = {
      openaiCompatibility: [existingOpenAI],
      claudeApiKeys: [existingKeyProvider],
      geminiApiKeys: [existingGemini],
      codexApiKeys: [existingKeyProvider],
      vertexApiKeys: [existingKeyProvider],
    };

    mocks.providersApi.getOpenAIProviders.mockResolvedValue([existingOpenAI]);
    mocks.providersApi.createOpenAIProvider.mockResolvedValue(undefined);
    mocks.providersApi.updateOpenAIProvider.mockResolvedValue(undefined);
    mocks.providersApi.createClaudeConfig.mockResolvedValue(undefined);
    mocks.providersApi.updateClaudeConfig.mockResolvedValue(undefined);
    mocks.providersApi.getGeminiKeys.mockResolvedValue([existingGemini]);
    mocks.providersApi.createGeminiKey.mockResolvedValue(undefined);
    mocks.providersApi.updateGeminiKey.mockResolvedValue(undefined);
    mocks.providersApi.getCodexConfigs.mockResolvedValue([existingKeyProvider]);
    mocks.providersApi.createCodexConfig.mockResolvedValue(undefined);
    mocks.providersApi.updateCodexConfig.mockResolvedValue(undefined);
    mocks.providersApi.getVertexConfigs.mockResolvedValue([existingKeyProvider]);
    mocks.providersApi.createVertexConfig.mockResolvedValue(undefined);
    mocks.providersApi.updateVertexConfig.mockResolvedValue(undefined);
    mocks.readBackClaudeConfigAfterSave.mockResolvedValue({
      claudeApiKeys: [existingKeyProvider],
      rawRecords: [{ id: 'p_north', 'api-key': 'key-1', 'base-url': 'https://one.example' }],
    });
    mocks.fetchConfig.mockImplementation(async (section: string) => {
      if (section === 'claude-api-key') return mocks.config.claudeApiKeys;
      if (section === 'gemini-api-key') return mocks.config.geminiApiKeys;
      if (section === 'codex-api-key') return mocks.config.codexApiKeys;
      if (section === 'vertex-api-key') return mocks.config.vertexApiKeys;
      return mocks.config.openaiCompatibility;
    });
    mocks.extensionsApi.getRoutingTargets.mockResolvedValue(makeTargets());
    mocks.extensionsApi.getGroupPolicy.mockResolvedValue(makePolicy());
    mocks.extensionsApi.saveGroupPolicy.mockResolvedValue(
      makePolicy({ etag: '"etag-saved"', applied_rev: 12 })
    );
  });

  afterEach(async () => {
    for (const renderer of mountedRenderers.splice(0)) {
      await act(async () => {
        renderer.unmount();
      });
    }
    vi.unstubAllGlobals();
  });

  const mount = async (element: ReactElement) => {
    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(element);
    });
    mountedRenderers.push(renderer);
    await flush();
    return renderer;
  };

  it('OpenAI create + assign group: saves provider with persistent staticId, re-fetches fresh ETag, and binds group', async () => {
    mocks.params = {};
    mocks.config.openaiCompatibility = [];
    mocks.providersApi.getOpenAIProviders.mockResolvedValueOnce([]);

    const initialPolicy = makePolicy({
      etag: '"etag-before-create"',
      applied_rev: 10,
      'provider-groups': [
        { id: 'primary', name: 'Primary', enabled: true, members: [] },
        { id: 'backup', name: 'Backup', enabled: true, members: [] },
      ],
    });
    const freshPolicyAfterCreate = makePolicy({
      etag: '"etag-after-create"',
      applied_rev: 11,
      'provider-groups': [
        { id: 'primary', name: 'Primary', enabled: true, members: [] },
        { id: 'backup', name: 'Backup', enabled: true, members: [] },
      ],
    });
    mocks.extensionsApi.getGroupPolicy
      .mockResolvedValueOnce(initialPolicy)
      .mockResolvedValueOnce(freshPolicyAfterCreate);

    let createdPayload: OpenAIProviderConfig | undefined;
    mocks.providersApi.createOpenAIProvider.mockImplementation(async (payload: OpenAIProviderConfig) => {
      createdPayload = payload;
    });
    mocks.providersApi.getOpenAIProviders.mockImplementation(async () =>
      createdPayload ? [createdPayload] : []
    );
    mocks.extensionsApi.getRoutingTargets.mockImplementation(async () =>
      makeTargets(
        createdPayload?.id
          ? [
              {
                target_kind: 'provider',
                target_id: createdPayload.id,
                static_id: createdPayload.id,
                provider: 'openai-compatibility',
                display_name: createdPayload.name,
                binding_rev: 'rev-newnorth-1',
              },
            ]
          : []
      )
    );

    const renderer = await mount(createElement(AiProvidersOpenAIEditLayout));

    // Fill name & baseUrl via outlet context
    const ctx = mocks.outletContext.current as {
      setForm: (updater: (prev: Record<string, unknown>) => Record<string, unknown>) => void;
    };
    await act(async () => {
      ctx.setForm((prev) => ({
        ...prev,
        name: 'NewNorth',
        baseUrl: 'https://new-north.example/v1',
      }));
    });

    // Assign group Primary
    const primaryBox = findGroupCheckbox(renderer.root, 'Primary');
    await act(async () => {
      primaryBox.props.onChange({ target: { checked: true } });
    });

    const saveBtn = findButtonByText(renderer.root, 'common.save');
    await act(async () => {
      await saveBtn.props.onClick();
    });
    await flush();

    expect(mocks.providersApi.createOpenAIProvider).toHaveBeenCalledTimes(1);
    expect(createdPayload?.id).toMatch(/^p_newnorth_/);

    // Step 2 re-fetched policy and submitted with fresh ETag (NOT stale initial ETag)
    expect(mocks.extensionsApi.getGroupPolicy).toHaveBeenCalledTimes(2);
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        etag: '"etag-after-create"',
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_connection_epoch: 4,
        expected_applied_rev: 11,
        provider_bindings: [
          expect.objectContaining({
            kind: 'provider',
            static_id: createdPayload!.id,
            expected_binding_rev: 'rev-newnorth-1',
            name: 'NewNorth',
          }),
        ],
        'provider-groups': expect.arrayContaining([
          expect.objectContaining({
            id: 'primary',
            members: [expect.objectContaining({ kind: 'provider', id: createdPayload!.id })],
          }),
        ]),
      }),
      expect.any(AbortSignal)
    );
    expect(mocks.navigate).toHaveBeenCalledWith('/ai-providers', { replace: true });
  });

  it('OpenAI edit URL + change group: avoids 412 by re-fetching fresh ETag after Step 1', async () => {
    const initialPolicy = makePolicy({ etag: '"etag-10"', applied_rev: 10 });
    const freshPolicyAfterUrlWrite = makePolicy({ etag: '"etag-11-url-changed"', applied_rev: 11 });
    mocks.extensionsApi.getGroupPolicy
      .mockResolvedValueOnce(initialPolicy)
      .mockResolvedValueOnce(freshPolicyAfterUrlWrite);

    const renderer = await mount(createElement(AiProvidersOpenAIEditLayout));

    const ctx = mocks.outletContext.current as {
      setForm: (updater: (prev: Record<string, unknown>) => Record<string, unknown>) => void;
    };
    await act(async () => {
      ctx.setForm((prev) => ({ ...prev, baseUrl: 'https://two.example/v1' }));
    });

    // Move from Primary -> Backup
    await act(async () => {
      findGroupCheckbox(renderer.root, 'Primary').props.onChange({ target: { checked: false } });
    });
    await act(async () => {
      findGroupCheckbox(renderer.root, 'Backup').props.onChange({ target: { checked: true } });
    });

    await act(async () => {
      await findButtonByText(renderer.root, 'common.save').props.onClick();
    });
    await flush();

    expect(mocks.providersApi.updateOpenAIProvider).toHaveBeenCalledTimes(1);
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        etag: '"etag-11-url-changed"',
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_connection_epoch: 4,
        expected_applied_rev: 11,
        'provider-groups': [
          expect.objectContaining({
            id: 'primary',
            members: [{ kind: 'key', id: 'p_north', weight: 1, enabled: true }],
          }),
          expect.objectContaining({
            id: 'backup',
            members: [
              { kind: 'provider', id: 'p_other', weight: 1, enabled: true },
              { kind: 'provider', id: 'p_north', weight: 1, enabled: true },
            ],
          }),
        ],
      }),
      expect.any(AbortSignal)
    );
  });

  it('OpenAI group-only edit (Case A): submits single-step saveGroupPolicy without calling provider update API', async () => {
    const renderer = await mount(createElement(AiProvidersOpenAIEditLayout));

    await act(async () => {
      findGroupCheckbox(renderer.root, 'Backup').props.onChange({ target: { checked: true } });
    });

    await act(async () => {
      await findButtonByText(renderer.root, 'common.save').props.onClick();
    });
    await flush();

    expect(mocks.providersApi.updateOpenAIProvider).not.toHaveBeenCalled();
    expect(mocks.providersApi.createOpenAIProvider).not.toHaveBeenCalled();
    expect(mocks.extensionsApi.getGroupPolicy).toHaveBeenCalledTimes(1);
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(1);
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        etag: '"etag-10"',
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_connection_epoch: 4,
        expected_applied_rev: 10,
      }),
      expect.any(AbortSignal)
    );
    expect(mocks.navigate).toHaveBeenCalledWith('/ai-providers', { replace: true });
  });

  it('OpenAI third-party concurrent group edit between steps: detects conflict, keeps draft, notifies user, and allows rebase + Step 2-only retry', async () => {
    const initialPolicy = makePolicy({ etag: '"etag-10"', applied_rev: 10 });
    const concurrentConflictPolicy = makePolicy({
      etag: '"etag-12-concurrent"',
      applied_rev: 12,
      'provider-groups': [
        { id: 'primary', name: 'Primary', enabled: true, members: [] },
        {
          id: 'backup',
          name: 'Backup',
          enabled: true,
          members: [{ kind: 'provider', id: 'p_other', weight: 1, enabled: true }],
        },
        { id: 'canary', name: 'Canary', enabled: true, members: [] },
      ],
    });
    mocks.extensionsApi.getGroupPolicy
      .mockResolvedValueOnce(initialPolicy)
      .mockResolvedValueOnce(concurrentConflictPolicy)
      .mockResolvedValueOnce(concurrentConflictPolicy)
      .mockResolvedValueOnce(concurrentConflictPolicy);

    const renderer = await mount(createElement(AiProvidersOpenAIEditLayout));

    const ctx = mocks.outletContext.current as {
      setForm: (updater: (prev: Record<string, unknown>) => Record<string, unknown>) => void;
    };
    await act(async () => {
      ctx.setForm((prev) => ({ ...prev, baseUrl: 'https://two.example/v1' }));
    });
    await act(async () => {
      findGroupCheckbox(renderer.root, 'Backup').props.onChange({ target: { checked: true } });
    });

    await act(async () => {
      await findButtonByText(renderer.root, 'common.save').props.onClick();
    });
    await flush();

    // Step 1 ran once, Step 2 aborted before PUT due to concurrent conflict
    expect(mocks.providersApi.updateOpenAIProvider).toHaveBeenCalledTimes(1);
    expect(mocks.extensionsApi.saveGroupPolicy).not.toHaveBeenCalled();
    expect(mocks.navigate).not.toHaveBeenCalled();

    // Draft kept intact (Backup still checked)
    expect(findGroupCheckbox(renderer.root, 'Backup').props.checked).toBe(true);

    // Clear user notification + inline notice + retry button label
    expect(mocks.showNotification).toHaveBeenCalledWith(
      expect.stringContaining('供应商已保存，分组绑定未保存'),
      'warning'
    );
    const retryNotice = renderer.root.findByProps({
      'data-testid': 'provider-group-binding-retry-notice',
    });
    expect(extractText(retryNotice)).toContain('供应商已保存，分组绑定未保存');
    expect(findButtonByText(renderer.root, '仅重试分组绑定')).toBeDefined();

    // User clicks "加载最新分组" to inspect/rebase onto latest snapshot, then retries ONLY Step 2
    const reloadBtn = renderer.root.findByProps({
      'data-testid': 'provider-group-binding-reload-btn',
    });
    await act(async () => {
      await reloadBtn.props.onClick();
    });
    await flush();

    // Draft selections still preserved and new Canary group is now visible
    expect(findGroupCheckbox(renderer.root, 'Backup').props.checked).toBe(true);
    expect(findGroupCheckbox(renderer.root, 'Canary')).toBeDefined();

    await act(async () => {
      await findButtonByText(renderer.root, '仅重试分组绑定').props.onClick();
    });
    await flush();

    // Step 1 was NEVER re-submitted; Step 2 succeeded with fresh ETag
    expect(mocks.providersApi.updateOpenAIProvider).toHaveBeenCalledTimes(1);
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(1);
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        etag: '"etag-12-concurrent"',
        expected_applied_rev: 12,
      }),
      expect.any(AbortSignal)
    );
    expect(mocks.navigate).toHaveBeenCalledWith('/ai-providers', { replace: true });
  });

  it('OpenAI create mode Step 2 failure -> locks saved provider baseline/index and retries ONLY Step 2 (no duplicate create)', async () => {
    mocks.params = {};
    mocks.config.openaiCompatibility = [];
    mocks.providersApi.getOpenAIProviders.mockResolvedValueOnce([]);

    const emptyGroupsPolicy = (etag: string, rev: number) =>
      makePolicy({
        etag,
        applied_rev: rev,
        'provider-groups': [
          { id: 'primary', name: 'Primary', enabled: true, members: [] },
          { id: 'backup', name: 'Backup', enabled: true, members: [] },
        ],
      });

    mocks.extensionsApi.getGroupPolicy
      .mockResolvedValueOnce(emptyGroupsPolicy('"etag-10"', 10))
      .mockResolvedValueOnce(emptyGroupsPolicy('"etag-11"', 11))
      .mockResolvedValueOnce(emptyGroupsPolicy('"etag-11"', 11))
      .mockResolvedValueOnce(emptyGroupsPolicy('"etag-12"', 12));

    let createdPayload: OpenAIProviderConfig | undefined;
    mocks.providersApi.createOpenAIProvider.mockImplementation(async (payload: OpenAIProviderConfig) => {
      createdPayload = payload;
    });
    mocks.providersApi.getOpenAIProviders.mockImplementation(async () =>
      createdPayload ? [createdPayload] : []
    );
    mocks.extensionsApi.getRoutingTargets.mockImplementation(async () =>
      makeTargets(
        createdPayload?.id
          ? [
              {
                target_kind: 'provider',
                target_id: createdPayload.id,
                static_id: createdPayload.id,
                provider: 'openai-compatibility',
                display_name: createdPayload.name,
                binding_rev: 'rev-retrysite-1',
              },
            ]
          : []
      )
    );

    mocks.extensionsApi.saveGroupPolicy
      .mockRejectedValueOnce(new Error('HTTP 503 temporary upstream unavailable'))
      .mockResolvedValueOnce(emptyGroupsPolicy('"etag-13"', 13));

    const renderer = await mount(createElement(AiProvidersOpenAIEditLayout));

    const ctx = mocks.outletContext.current as {
      setForm: (updater: (prev: Record<string, unknown>) => Record<string, unknown>) => void;
    };
    await act(async () => {
      ctx.setForm((prev) => ({
        ...prev,
        name: 'RetrySite',
        baseUrl: 'https://retry.example/v1',
      }));
    });
    await act(async () => {
      findGroupCheckbox(renderer.root, 'Primary').props.onChange({ target: { checked: true } });
    });

    // First Save: Step 1 creates provider, Step 2 fails with 503
    await act(async () => {
      await findButtonByText(renderer.root, 'common.save').props.onClick();
    });
    await flush();

    expect(mocks.providersApi.createOpenAIProvider).toHaveBeenCalledTimes(1);
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(1);
    expect(mocks.navigate).not.toHaveBeenCalled();
    expect(findGroupCheckbox(renderer.root, 'Primary').props.checked).toBe(true);
    expect(mocks.showNotification).toHaveBeenCalledWith(
      expect.stringContaining('供应商已保存，分组绑定未保存'),
      'warning'
    );

    // Second Save ("仅重试分组绑定"): ONLY Step 2 executes, NEVER re-creates or updates provider
    const retryBtn = findButtonByText(renderer.root, '仅重试分组绑定');
    await act(async () => {
      await retryBtn.props.onClick();
    });
    await flush();

    expect(mocks.providersApi.createOpenAIProvider).toHaveBeenCalledTimes(1);
    expect(mocks.providersApi.updateOpenAIProvider).not.toHaveBeenCalled();
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(2);
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenLastCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        etag: '"etag-12"',
        expected_applied_rev: 12,
        provider_bindings: [
          expect.objectContaining({
            kind: 'provider',
            static_id: createdPayload!.id,
            expected_binding_rev: 'rev-retrysite-1',
            name: 'RetrySite',
          }),
        ],
      }),
      expect.any(AbortSignal)
    );
    expect(mocks.navigate).toHaveBeenCalledWith('/ai-providers', { replace: true });
  });

  it('invalidates locked Step 1 & pending group retry when managementKey changes on the same managerServiceBase', async () => {
    mocks.extensionsApi.getGroupPolicy
      .mockResolvedValueOnce(makePolicy({ etag: '"etag-10"', applied_rev: 10 }))
      .mockResolvedValueOnce(makePolicy({ etag: '"etag-11"', applied_rev: 11 }))
      .mockResolvedValueOnce(makePolicy({ etag: '"etag-new-cred"', applied_rev: 1 }));
    mocks.extensionsApi.saveGroupPolicy.mockRejectedValueOnce(new Error('Step 2 failed'));

    const renderer = await mount(createElement(AiProvidersOpenAIEditLayout));

    const ctx = mocks.outletContext.current as {
      setForm: (updater: (prev: Record<string, unknown>) => Record<string, unknown>) => void;
    };
    await act(async () => {
      ctx.setForm((prev) => ({ ...prev, baseUrl: 'https://two.example/v1' }));
    });
    await act(async () => {
      findGroupCheckbox(renderer.root, 'Backup').props.onChange({ target: { checked: true } });
    });

    // Step 1 succeeds, Step 2 fails -> enters pending group retry mode
    await act(async () => {
      await findButtonByText(renderer.root, 'common.save').props.onClick();
    });
    await flush();
    expect(findButtonByText(renderer.root, '仅重试分组绑定')).toBeDefined();
    expect(
      renderer.root.findAllByProps({ 'data-testid': 'provider-group-binding-retry-notice' })
    ).toHaveLength(1);

    // Switch managementKey on the SAME managerServiceBase -> staged retry state must reset
    mocks.auth = {
      ...mocks.auth,
      managementKey: 'different-admin-secret',
    };
    await act(async () => {
      renderer.update(createElement(AiProvidersOpenAIEditLayout));
    });
    await flush();

    expect(
      renderer.root.findAllByProps({ 'data-testid': 'provider-group-binding-retry-notice' })
    ).toHaveLength(0);
    expect(findButtonByText(renderer.root, 'common.save')).toBeDefined();
  });

  const otherFourPages: Array<{
    name: string;
    render: () => ReactElement;
    setupMode?: () => void;
    mutateUrl: (renderer: ReactTestRenderer) => Promise<void>;
    getUpdateSpy: () => ReturnType<typeof vi.fn>;
    getCreateSpy: () => ReturnType<typeof vi.fn>;
  }> = [
    {
      name: 'Claude (AiProvidersClaudeEditLayout)',
      render: () => createElement(AiProvidersClaudeEditLayout),
      setupMode: () => {
        mocks.activeOutletMode = 'claude';
      },
      mutateUrl: async () => {
        const ctx = mocks.outletContext.current as {
          setForm: (updater: (prev: Record<string, unknown>) => Record<string, unknown>) => void;
        };
        await act(async () => {
          ctx.setForm((prev) => ({ ...prev, baseUrl: 'https://two.example' }));
        });
      },
      getUpdateSpy: () => mocks.providersApi.updateClaudeConfig,
      getCreateSpy: () => mocks.providersApi.createClaudeConfig,
    },
    {
      name: 'Gemini (AiProvidersGeminiEditPage)',
      render: () => createElement(AiProvidersGeminiEditPage),
      mutateUrl: async (renderer) => {
        const urlInput = renderer.root
          .findAllByType('input')
          .find((node) => node.props.value === 'https://one.example')!;
        await act(async () => {
          urlInput.props.onChange({ target: { value: 'https://two.example' } });
        });
      },
      getUpdateSpy: () => mocks.providersApi.updateGeminiKey,
      getCreateSpy: () => mocks.providersApi.createGeminiKey,
    },
    {
      name: 'Codex (AiProvidersCodexEditPage)',
      render: () => createElement(AiProvidersCodexEditPage),
      mutateUrl: async (renderer) => {
        const urlInput = renderer.root
          .findAllByType('input')
          .find((node) => node.props.value === 'https://one.example')!;
        await act(async () => {
          urlInput.props.onChange({ target: { value: 'https://two.example' } });
        });
      },
      getUpdateSpy: () => mocks.providersApi.updateCodexConfig,
      getCreateSpy: () => mocks.providersApi.createCodexConfig,
    },
    {
      name: 'Vertex (AiProvidersVertexEditPage)',
      render: () => createElement(AiProvidersVertexEditPage),
      mutateUrl: async (renderer) => {
        const urlInput = renderer.root
          .findAllByType('input')
          .find((node) => node.props.value === 'https://one.example')!;
        await act(async () => {
          urlInput.props.onChange({ target: { value: 'https://two.example' } });
        });
      },
      getUpdateSpy: () => mocks.providersApi.updateVertexConfig,
      getCreateSpy: () => mocks.providersApi.createVertexConfig,
    },
  ];

  it.each(otherFourPages)(
    '$name executes Case A (group-only), Case B (staged rebase), and Step 2 failure -> retry group only',
    async ({ render, setupMode, mutateUrl, getUpdateSpy, getCreateSpy }) => {
      setupMode?.();

      // --- Part 1: Case A (group-only edit -> single-step saveGroupPolicy, no provider write) ---
      const rendererA = await mount(render());
      await act(async () => {
        findGroupCheckbox(rendererA.root, 'Backup').props.onChange({ target: { checked: true } });
      });
      await act(async () => {
        await findButtonByText(rendererA.root, 'common.save').props.onClick();
      });
      await flush();

      expect(getUpdateSpy()).not.toHaveBeenCalled();
      expect(getCreateSpy()).not.toHaveBeenCalled();
      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(1);
      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledWith(
        'https://panel.example/api/v2/cpamp',
        'admin-secret',
        expect.objectContaining({
          etag: '"etag-10"',
          expected_applied_rev: 10,
          provider_bindings: [
            expect.objectContaining({
              kind: 'key',
              static_id: 'p_north',
            }),
          ],
        }),
        expect.any(AbortSignal)
      );

      await act(async () => {
        rendererA.unmount();
      });
      mountedRenderers.pop();

      // --- Part 2: Case B (edit URL + change group) with Step 2 failure -> retry Step 2 only ---
      vi.clearAllMocks();
      useClaudeEditDraftStore.setState({ drafts: {}, refCounts: {} });
      setupMode?.();
      mocks.extensionsApi.getRoutingTargets.mockResolvedValue(makeTargets());
      mocks.extensionsApi.getGroupPolicy
        .mockResolvedValueOnce(makePolicy({ etag: '"etag-20"', applied_rev: 20 }))
        .mockResolvedValueOnce(makePolicy({ etag: '"etag-21-fresh"', applied_rev: 21 }))
        .mockResolvedValueOnce(makePolicy({ etag: '"etag-21-fresh"', applied_rev: 21 }))
        .mockResolvedValueOnce(makePolicy({ etag: '"etag-22-retry"', applied_rev: 22 }));
      mocks.extensionsApi.saveGroupPolicy
        .mockRejectedValueOnce(new Error('HTTP 412 race during step 2'))
        .mockResolvedValueOnce(makePolicy({ etag: '"etag-23"', applied_rev: 23 }));

      const rendererB = await mount(render());
      await mutateUrl(rendererB);
      await act(async () => {
        findGroupCheckbox(rendererB.root, 'Backup').props.onChange({ target: { checked: true } });
      });

      // Attempt 1: Step 1 succeeds and locks baseline; Step 2 fails with 412
      await act(async () => {
        await findButtonByText(rendererB.root, 'common.save').props.onClick();
      });
      await flush();

      expect(getUpdateSpy()).toHaveBeenCalledTimes(1);
      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(1);
      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledWith(
        'https://panel.example/api/v2/cpamp',
        'admin-secret',
        expect.objectContaining({
          etag: '"etag-21-fresh"',
          expected_applied_rev: 21,
          provider_bindings: [
            expect.objectContaining({
              kind: 'key',
              static_id: 'p_north',
            }),
          ],
        }),
        expect.any(AbortSignal)
      );
      expect(mocks.navigate).not.toHaveBeenCalled();
      expect(findGroupCheckbox(rendererB.root, 'Backup').props.checked).toBe(true);
      expect(mocks.showNotification).toHaveBeenCalledWith(
        expect.stringContaining('供应商已保存，分组绑定未保存'),
        'warning'
      );

      // Attempt 2: Retry ONLY Step 2 (provider update count MUST remain 1)
      await act(async () => {
        await findButtonByText(rendererB.root, '仅重试分组绑定').props.onClick();
      });
      await flush();

      expect(getUpdateSpy()).toHaveBeenCalledTimes(1);
      expect(getCreateSpy()).not.toHaveBeenCalled();
      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(2);
      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenLastCalledWith(
        'https://panel.example/api/v2/cpamp',
        'admin-secret',
        expect.objectContaining({ etag: '"etag-22-retry"', expected_applied_rev: 22 }),
        expect.any(AbortSignal)
      );
      expect(mocks.navigate).toHaveBeenCalledWith('/ai-providers', { replace: true });
    }
  );
});
