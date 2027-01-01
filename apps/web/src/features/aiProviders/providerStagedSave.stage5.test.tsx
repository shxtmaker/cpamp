import { createElement, type ReactElement, type ReactNode } from 'react';
import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  ExtensionCapabilitiesResponse,
  GeminiKeyConfig,
  GroupPolicyResponse,
  OpenAIProviderConfig,
  ProviderKeyConfig,
  RoutingTargetsResponse,
} from '@/types';
import {
  ProviderGroupBindingConflictError,
  commitProviderGroupBindings,
  commitProviderGroupBindingsWithRebase,
  validateAndBuildGroupPolicyPreconditions,
} from './providerGroupBinding';
import { resolveCanWriteGroupPolicyForRuntime } from '@/components/providers/hooks/useExtensionCapabilities';
import { parseWireUint64 } from '@/utils/connectionScopeGeneration';

interface Deferred<T> {
  promise: Promise<T>;
  resolve: (value: T) => void;
  reject: (err: unknown) => void;
}

function createDeferred<T>(): Deferred<T> {
  let resolve!: (value: T) => void;
  let reject!: (err: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

const mocks = vi.hoisted(() => ({
  params: { index: '0' } as Record<string, string | undefined>,
  auth: {
    apiBase: 'https://conn-a.example',
    managementKey: 'secret-key-conn-a-never-in-state',
    connectionStatus: 'connected',
  },
  clientEpoch: { current: 1 },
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
    managerServiceBase: 'https://conn-a.example/api/v2/cpamp',
    hasGroupRoutingV1: true,
    hasGroupBindingGuardV1: true,
    hasKeyHeadersV1: false,
    writable: true,
    canWriteGroupPolicy: true,
    trialHold: false,
    serverId: 'srv-a',
    bootId: 'boot-a',
    connectionEpoch: 4 as number | undefined,
    connectionEpochStr: '4' as string | undefined,
    response: {
      status: 'ok',
      supported: true,
      writable: true,
      server_id: 'srv-a',
      boot_id: 'boot-a',
      connection_epoch: 4,
      connection_epoch_str: '4',
      capabilities: ['group_routing_v1', 'group_binding_guard_v1'],
      allowed_actions: ['group_write'],
    } as ExtensionCapabilitiesResponse,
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

vi.mock('@/components/providers/hooks/useExtensionCapabilities', async () => {
  const actual = await vi.importActual<
    typeof import('@/components/providers/hooks/useExtensionCapabilities')
  >('@/components/providers/hooks/useExtensionCapabilities');
  return {
    ...actual,
    useExtensionCapabilities: () => mocks.extensionCaps,
  };
});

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
  apiClient: {
    getConnectionEpoch: () => mocks.clientEpoch.current,
  },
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

const flush = async () => {
  for (let i = 0; i < 6; i += 1) {
    await act(async () => {
      await Promise.resolve();
    });
  }
};

const extractText = (node: ReactTestInstance): string =>
  node.children
    .map((child) =>
      typeof child === 'string' || typeof child === 'number' ? String(child) : extractText(child)
    )
    .join(' ');

const findButtonByText = (root: ReactTestInstance, label: string): ReactTestInstance => {
  const match = root.findAllByType('button').find((btn) => extractText(btn).includes(label));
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

const makePolicy = (overrides?: Partial<GroupPolicyResponse>): GroupPolicyResponse => {
  const appliedRev = overrides?.applied_rev ?? 10;
  const connectionEpoch = overrides?.connection_epoch ?? 4;
  return {
    status: 'ok',
    server_id: 'srv-a',
    boot_id: 'boot-a',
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
          { kind: 'provider', id: 'p_a', weight: 1, enabled: true },
          { kind: 'key', id: 'p_a', weight: 1, enabled: true },
        ],
      },
      {
        id: 'backup',
        name: 'Backup',
        enabled: true,
        strategy: 'round-robin',
        'fallback-groups': [],
        members: [{ kind: 'provider', id: 'p_b', weight: 1, enabled: true }],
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
  providerKind: 'openai' | 'claude' | 'gemini' | 'codex' | 'vertex',
  ids: Array<{ static_id: string; binding_rev?: string; name?: string }>
): RoutingTargetsResponse => ({
  status: 'ok',
  server_id: 'srv-a',
  boot_id: 'boot-a',
  connection_epoch: 4,
  connection_epoch_str: '4',
  applied_rev: 10,
  applied_rev_str: '10',
  targets: ids.map((item) => ({
    target_id: item.static_id,
    static_id: item.static_id,
    target_kind: providerKind === 'openai' ? 'provider' : 'key',
    provider: providerKind === 'openai' ? 'openai-compatibility' : providerKind,
    display_name: item.name ?? item.static_id,
    binding_rev: item.binding_rev ?? `rev-${item.static_id}`,
    disabled: false,
    available: true,
  })),
});

interface PageHarnessSpec {
  kind: 'openai' | 'claude' | 'gemini' | 'codex' | 'vertex';
  expectedTargetKind: 'provider' | 'key';
  render: () => ReactElement;
  setupMode?: () => void;
  mutateUrl: (renderer: ReactTestRenderer, nextUrl: string) => Promise<void>;
  setCreateFields: (renderer: ReactTestRenderer) => Promise<void>;
  setReadbackList: (rows: Array<{ id?: string; name?: string; apiKey?: string; baseUrl?: string }>) => void;
  setReadbackError: (err: Error) => void;
  getCreateSpy: () => ReturnType<typeof vi.fn>;
  getUpdateSpy: () => ReturnType<typeof vi.fn>;
  mockWriteErrorOnce: (err: Error) => void;
}

const FIVE_PAGE_SPECS: PageHarnessSpec[] = [
  {
    kind: 'openai',
    expectedTargetKind: 'provider',
    render: () => createElement(AiProvidersOpenAIEditLayout),
    setupMode: () => {
      mocks.activeOutletMode = 'openai';
    },
    mutateUrl: async (_renderer, nextUrl) => {
      const ctx = mocks.outletContext.current as {
        setForm: (updater: (prev: Record<string, unknown>) => Record<string, unknown>) => void;
      };
      await act(async () => {
        ctx.setForm((prev) => ({ ...prev, baseUrl: nextUrl }));
      });
    },
    setCreateFields: async () => {
      const ctx = mocks.outletContext.current as {
        setForm: (updater: (prev: Record<string, unknown>) => Record<string, unknown>) => void;
      };
      await act(async () => {
        ctx.setForm((prev) => ({
          ...prev,
          name: 'SiteCreated',
          baseUrl: 'https://created.example/v1',
        }));
      });
    },
    setReadbackList: (rows) => {
      mocks.providersApi.getOpenAIProviders.mockResolvedValue(
        rows.map((r) => ({
          id: r.id,
          name: r.name ?? 'Site',
          baseUrl: r.baseUrl ?? 'https://one.example/v1',
          apiKeyEntries: [{ apiKey: r.apiKey ?? 'sk-1' }],
          models: [{ name: 'gpt-4o' }],
        }))
      );
    },
    setReadbackError: (err) => {
      mocks.providersApi.getOpenAIProviders.mockRejectedValue(err);
    },
    getCreateSpy: () => mocks.providersApi.createOpenAIProvider,
    getUpdateSpy: () => mocks.providersApi.updateOpenAIProvider,
    mockWriteErrorOnce: (err) => {
      mocks.providersApi.createOpenAIProvider.mockRejectedValueOnce(err);
    },
  },
  {
    kind: 'claude',
    expectedTargetKind: 'key',
    render: () => createElement(AiProvidersClaudeEditLayout),
    setupMode: () => {
      mocks.activeOutletMode = 'claude';
    },
    mutateUrl: async (_renderer, nextUrl) => {
      const ctx = mocks.outletContext.current as {
        setForm: (updater: (prev: Record<string, unknown>) => Record<string, unknown>) => void;
      };
      await act(async () => {
        ctx.setForm((prev) => ({ ...prev, baseUrl: nextUrl }));
      });
    },
    setCreateFields: async () => {
      const ctx = mocks.outletContext.current as {
        setForm: (updater: (prev: Record<string, unknown>) => Record<string, unknown>) => void;
      };
      await act(async () => {
        ctx.setForm((prev) => ({
          ...prev,
          name: 'SiteCreated',
          apiKey: 'sk-created',
          baseUrl: 'https://created.example',
        }));
      });
    },
    setReadbackList: (rows) => {
      const claudeApiKeys = rows.map((r) => ({
        id: r.id,
        name: r.name ?? 'Site',
        apiKey: r.apiKey ?? 'key-1',
        baseUrl: r.baseUrl ?? 'https://one.example',
        headers: {},
        models: [],
        excludedModels: [],
      }));
      mocks.readBackClaudeConfigAfterSave.mockResolvedValue({
        claudeApiKeys,
        rawRecords: claudeApiKeys.map((item) => ({
          id: item.id,
          'api-key': item.apiKey,
          'base-url': item.baseUrl,
        })),
      });
    },
    setReadbackError: (err) => {
      mocks.readBackClaudeConfigAfterSave.mockRejectedValue(err);
    },
    getCreateSpy: () => mocks.providersApi.createClaudeConfig,
    getUpdateSpy: () => mocks.providersApi.updateClaudeConfig,
    mockWriteErrorOnce: (err) => {
      mocks.providersApi.createClaudeConfig.mockRejectedValueOnce(err);
    },
  },
  {
    kind: 'gemini',
    expectedTargetKind: 'key',
    render: () => createElement(AiProvidersGeminiEditPage),
    mutateUrl: async (renderer, nextUrl) => {
      const urlInput = renderer.root
        .findAllByType('input')
        .find((node) => typeof node.props.value === 'string' && node.props.value.startsWith('https://'))!;
      await act(async () => {
        urlInput.props.onChange({ target: { value: nextUrl } });
      });
    },
    setCreateFields: async (renderer) => {
      const inputs = renderer.root.findAllByType('input');
      await act(async () => {
        inputs[0].props.onChange({ target: { value: 'SiteCreated' } });
        inputs[1].props.onChange({ target: { value: 'gem-created' } });
      });
    },
    setReadbackList: (rows) => {
      mocks.providersApi.getGeminiKeys.mockResolvedValue(
        rows.map((r) => ({
          id: r.id,
          name: r.name ?? 'Site',
          apiKey: r.apiKey ?? 'gem-1',
          baseUrl: r.baseUrl ?? 'https://one.example',
          headers: {},
          models: [],
          excludedModels: [],
        }))
      );
    },
    setReadbackError: (err) => {
      mocks.providersApi.getGeminiKeys.mockRejectedValue(err);
    },
    getCreateSpy: () => mocks.providersApi.createGeminiKey,
    getUpdateSpy: () => mocks.providersApi.updateGeminiKey,
    mockWriteErrorOnce: (err) => {
      mocks.providersApi.createGeminiKey.mockRejectedValueOnce(err);
    },
  },
  {
    kind: 'codex',
    expectedTargetKind: 'key',
    render: () => createElement(AiProvidersCodexEditPage),
    mutateUrl: async (renderer, nextUrl) => {
      const urlInput = renderer.root
        .findAllByType('input')
        .find((node) => typeof node.props.value === 'string' && node.props.value.startsWith('https://'))!;
      await act(async () => {
        urlInput.props.onChange({ target: { value: nextUrl } });
      });
    },
    setCreateFields: async (renderer) => {
      const inputs = renderer.root.findAllByType('input');
      // name, apiKey, priority, weight, prefix, baseUrl
      await act(async () => {
        inputs[0].props.onChange({ target: { value: 'SiteCreated' } });
        inputs[1].props.onChange({ target: { value: 'codex-created' } });
        inputs[5].props.onChange({ target: { value: 'https://created.example' } });
      });
    },
    setReadbackList: (rows) => {
      mocks.providersApi.getCodexConfigs.mockResolvedValue(
        rows.map((r) => ({
          id: r.id,
          name: r.name ?? 'Site',
          apiKey: r.apiKey ?? 'key-1',
          baseUrl: r.baseUrl ?? 'https://one.example',
          headers: {},
          models: [],
          excludedModels: [],
        }))
      );
    },
    setReadbackError: (err) => {
      mocks.providersApi.getCodexConfigs.mockRejectedValue(err);
    },
    getCreateSpy: () => mocks.providersApi.createCodexConfig,
    getUpdateSpy: () => mocks.providersApi.updateCodexConfig,
    mockWriteErrorOnce: (err) => {
      mocks.providersApi.createCodexConfig.mockRejectedValueOnce(err);
    },
  },
  {
    kind: 'vertex',
    expectedTargetKind: 'key',
    render: () => createElement(AiProvidersVertexEditPage),
    mutateUrl: async (renderer, nextUrl) => {
      const urlInput = renderer.root
        .findAllByType('input')
        .find((node) => typeof node.props.value === 'string' && node.props.value.startsWith('https://'))!;
      await act(async () => {
        urlInput.props.onChange({ target: { value: nextUrl } });
      });
    },
    setCreateFields: async (renderer) => {
      const inputs = renderer.root.findAllByType('input');
      await act(async () => {
        inputs[0].props.onChange({ target: { value: 'SiteCreated' } });
        inputs[1].props.onChange({ target: { value: 'vertex-created' } });
      });
    },
    setReadbackList: (rows) => {
      mocks.providersApi.getVertexConfigs.mockResolvedValue(
        rows.map((r) => ({
          id: r.id,
          name: r.name ?? 'Site',
          apiKey: r.apiKey ?? 'key-1',
          baseUrl: r.baseUrl ?? 'https://one.example',
          headers: {},
          models: [],
          excludedModels: [],
        }))
      );
    },
    setReadbackError: (err) => {
      mocks.providersApi.getVertexConfigs.mockRejectedValue(err);
    },
    getCreateSpy: () => mocks.providersApi.createVertexConfig,
    getUpdateSpy: () => mocks.providersApi.updateVertexConfig,
    mockWriteErrorOnce: (err) => {
      mocks.providersApi.createVertexConfig.mockRejectedValueOnce(err);
    },
  },
];

describe('Stage 5 (T7) Five-Provider Staged Save V01–V05 & V32 Regression Matrix', () => {
  const mountedRenderers: ReactTestRenderer[] = [];

  const resetDefaults = (kind: PageHarnessSpec['kind'] = 'openai') => {
    vi.resetAllMocks();
    vi.stubGlobal('window', { addEventListener: vi.fn(), removeEventListener: vi.fn() });
    useOpenAIEditDraftStore.setState({ drafts: {}, refCounts: {} });
    useClaudeEditDraftStore.setState({ drafts: {}, refCounts: {} });

    mocks.params = { index: '0' };
    mocks.clientEpoch.current = 1;
    mocks.auth = {
      apiBase: 'https://conn-a.example',
      managementKey: 'secret-key-conn-a-never-in-state',
      connectionStatus: 'connected',
    };
    mocks.activeOutletMode = kind === 'claude' ? 'claude' : 'openai';
    mocks.outletContext.current = null;
    mocks.extensionCaps = {
      runtimeMode: 'full_web',
      managerServiceAvailable: true,
      managerServiceBase: 'https://conn-a.example/api/v2/cpamp',
      hasGroupRoutingV1: true,
      hasGroupBindingGuardV1: true,
      hasKeyHeadersV1: false,
      writable: true,
      canWriteGroupPolicy: true,
      trialHold: false,
      serverId: 'srv-a',
      bootId: 'boot-a',
      connectionEpoch: 4,
      connectionEpochStr: '4',
      response: {
        status: 'ok',
        supported: true,
        writable: true,
        server_id: 'srv-a',
        boot_id: 'boot-a',
        connection_epoch: 4,
        connection_epoch_str: '4',
        capabilities: ['group_routing_v1', 'group_binding_guard_v1'],
        allowed_actions: ['group_write'],
      },
    };

    const openaiA: OpenAIProviderConfig = {
      id: 'p_a',
      name: 'ProviderA',
      baseUrl: 'https://one.example/v1',
      apiKeyEntries: [{ apiKey: 'sk-a' }],
      models: [{ name: 'gpt-4o' }],
    };
    const keyA: ProviderKeyConfig = {
      id: 'p_a',
      name: 'ProviderA',
      apiKey: 'key-a',
      baseUrl: 'https://one.example',
      headers: {},
      models: [],
      excludedModels: [],
    };
    const gemA: GeminiKeyConfig = {
      id: 'p_a',
      name: 'ProviderA',
      apiKey: 'gem-a',
      baseUrl: 'https://one.example',
      headers: {},
      models: [],
      excludedModels: [],
    };

    mocks.config = {
      openaiCompatibility: [openaiA],
      claudeApiKeys: [keyA],
      geminiApiKeys: [gemA],
      codexApiKeys: [keyA],
      vertexApiKeys: [keyA],
    };

    mocks.providersApi.getOpenAIProviders.mockResolvedValue([openaiA]);
    mocks.providersApi.createOpenAIProvider.mockResolvedValue(undefined);
    mocks.providersApi.updateOpenAIProvider.mockResolvedValue(undefined);
    mocks.providersApi.createClaudeConfig.mockResolvedValue(undefined);
    mocks.providersApi.updateClaudeConfig.mockResolvedValue(undefined);
    mocks.providersApi.getGeminiKeys.mockResolvedValue([gemA]);
    mocks.providersApi.createGeminiKey.mockResolvedValue(undefined);
    mocks.providersApi.updateGeminiKey.mockResolvedValue(undefined);
    mocks.providersApi.getCodexConfigs.mockResolvedValue([keyA]);
    mocks.providersApi.createCodexConfig.mockResolvedValue(undefined);
    mocks.providersApi.updateCodexConfig.mockResolvedValue(undefined);
    mocks.providersApi.getVertexConfigs.mockResolvedValue([keyA]);
    mocks.providersApi.createVertexConfig.mockResolvedValue(undefined);
    mocks.providersApi.updateVertexConfig.mockResolvedValue(undefined);
    mocks.readBackClaudeConfigAfterSave.mockResolvedValue({
      claudeApiKeys: [keyA],
      rawRecords: [{ id: 'p_a', 'api-key': 'key-a', 'base-url': 'https://one.example' }],
    });
    mocks.fetchConfig.mockImplementation(async (section: string) => {
      if (section === 'claude-api-key') return mocks.config.claudeApiKeys;
      if (section === 'gemini-api-key') return mocks.config.geminiApiKeys;
      if (section === 'codex-api-key') return mocks.config.codexApiKeys;
      if (section === 'vertex-api-key') return mocks.config.vertexApiKeys;
      return mocks.config.openaiCompatibility;
    });
    mocks.extensionsApi.getRoutingTargets.mockResolvedValue(
      makeTargets(kind, [{ static_id: 'p_a', name: 'ProviderA', binding_rev: 'rev-a-1' }])
    );
    mocks.extensionsApi.getGroupPolicy.mockResolvedValue(makePolicy());
    mocks.extensionsApi.saveGroupPolicy.mockResolvedValue(
      makePolicy({ etag: '"etag-11"', applied_rev: 11 })
    );
  };

  beforeEach(() => {
    resetDefaults('openai');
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

  it.each(FIVE_PAGE_SPECS)(
    'V01 [$kind]: missing A (only B remains), duplicate ID, empty list, and readback failure all enter "供应商已保存，分组待核对" with ZERO group PUTs',
    async (spec) => {
      const failureModes: Array<{
        label: string;
        configure: () => void;
      }> = [
        {
          label: 'only neighbor B remains',
          configure: () => spec.setReadbackList([{ id: 'p_b', name: 'NeighborB' }]),
        },
        {
          label: 'duplicate static_id A',
          configure: () =>
            spec.setReadbackList([
              { id: 'p_a', name: 'ProviderA' },
              { id: 'p_a', name: 'ProviderA-Dup' },
            ]),
        },
        {
          label: 'empty list',
          configure: () => spec.setReadbackList([]),
        },
        {
          label: 'readback network failure',
          configure: () => spec.setReadbackError(new Error('503 readback failed')),
        },
      ];

      for (const mode of failureModes) {
        resetDefaults(spec.kind);
        spec.setupMode?.();
        const renderer = await mount(spec.render());

        await spec.mutateUrl(renderer, 'https://two.example');
        await act(async () => {
          findGroupCheckbox(renderer.root, 'Backup').props.onChange({ target: { checked: true } });
        });

        mode.configure();

        await act(async () => {
          await findButtonByText(renderer.root, 'common.save').props.onClick();
        });
        await flush();

        expect(spec.getUpdateSpy(), `${spec.kind}/${mode.label}`).toHaveBeenCalledTimes(1);
        expect(mocks.extensionsApi.saveGroupPolicy, `${spec.kind}/${mode.label}`).toHaveBeenCalledTimes(0);
        expect(mocks.navigate, `${spec.kind}/${mode.label}`).not.toHaveBeenCalled();
        expect(mocks.showNotification, `${spec.kind}/${mode.label}`).toHaveBeenCalledWith(
          expect.stringContaining('供应商已保存，分组待核对'),
          'warning'
        );
        const notice = renderer.root.findByProps({
          'data-testid': 'provider-group-binding-retry-notice',
        });
        expect(extractText(notice)).toContain('供应商已保存，分组待核对');

        // Re-verifying does NOT re-create/re-update provider; only re-reads and binds once A is back.
        spec.setReadbackList([{ id: 'p_a', name: 'ProviderA', baseUrl: 'https://two.example' }]);
        await act(async () => {
          await findButtonByText(renderer.root, '重新核对分组').props.onClick();
        });
        await flush();

        expect(spec.getUpdateSpy(), `${spec.kind}/${mode.label} after recheck`).toHaveBeenCalledTimes(1);
        expect(mocks.extensionsApi.saveGroupPolicy, `${spec.kind}/${mode.label} after recheck`).toHaveBeenCalledTimes(1);
        expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledWith(
          'https://conn-a.example/api/v2/cpamp',
          'secret-key-conn-a-never-in-state',
          expect.objectContaining({
            provider_bindings: [
              expect.objectContaining({
                kind: spec.expectedTargetKind,
                static_id: 'p_a',
                expected_binding_rev: 'rev-a-1',
              }),
            ],
          }),
          expect.any(AbortSignal)
        );
        // Native key providers must NOT send `name` in provider_bindings (CPA v8_handler contract).
        const sentBinding = mocks.extensionsApi.saveGroupPolicy.mock.calls[0][2].provider_bindings[0];
        if (spec.expectedTargetKind === 'key') {
          expect(sentBinding.name).toBeUndefined();
        } else {
          expect(sentBinding.name).toBe('ProviderA');
        }

        await act(async () => {
          renderer.unmount();
        });
        mountedRenderers.pop();
      }
    }
  );

  it.each(FIVE_PAGE_SPECS)(
    'V02 [$kind]: create timeout -> "保存结果待核对" verifies pinned static_id (reordered list), creates AT MOST ONCE, and Step 2 412 readback already-applied completes without duplicate PUT',
    async (spec) => {
      resetDefaults(spec.kind);
      spec.setupMode?.();
      mocks.params = {};
      mocks.config = {
        openaiCompatibility: [],
        claudeApiKeys: [],
        geminiApiKeys: [],
        codexApiKeys: [],
        vertexApiKeys: [],
      };
      mocks.providersApi.getOpenAIProviders.mockResolvedValueOnce([]);
      mocks.providersApi.getVertexConfigs.mockResolvedValueOnce([]);

      const emptyPolicy = makePolicy({
        'provider-groups': [
          { id: 'primary', name: 'Primary', enabled: true, members: [] },
          { id: 'backup', name: 'Backup', enabled: true, members: [] },
        ],
      });
      mocks.extensionsApi.getGroupPolicy.mockResolvedValue(emptyPolicy);

      const renderer = await mount(spec.render());
      await spec.setCreateFields(renderer);
      await act(async () => {
        findGroupCheckbox(renderer.root, 'Primary').props.onChange({ target: { checked: true } });
      });

      // Capture the pinned static_id from the timed-out create attempt.
      let pinnedStaticId = '';
      spec.getCreateSpy().mockImplementationOnce(async (payload: { id?: string }) => {
        pinnedStaticId = payload.id ?? '';
        throw Object.assign(new Error('network timeout after dispatch'), { code: 'ECONNABORTED' });
      });

      await act(async () => {
        await findButtonByText(renderer.root, 'common.save').props.onClick();
      });
      await flush();

      expect(spec.getCreateSpy()).toHaveBeenCalledTimes(1);
      expect(pinnedStaticId).toMatch(/^p_/);
      expect(mocks.extensionsApi.saveGroupPolicy).not.toHaveBeenCalled();
      expect(mocks.showNotification).toHaveBeenCalledWith(
        expect.stringContaining('保存结果待核对'),
        'warning'
      );

      // Server actually committed the create and reordered the list: [other, pinnedStaticId].
      spec.setReadbackList([
        { id: 'p_other_first', name: 'OtherFirst' },
        { id: pinnedStaticId, name: 'SiteCreated' },
      ]);
      mocks.extensionsApi.getRoutingTargets.mockResolvedValue(
        makeTargets(spec.kind, [
          { static_id: 'p_other_first', name: 'OtherFirst', binding_rev: 'rev-other' },
          { static_id: pinnedStaticId, name: 'SiteCreated', binding_rev: 'rev-created-1' },
        ])
      );

      // Step 2 returns 412, but readback reveals the desired group membership IS already applied!
      const appliedPolicy = makePolicy({
        etag: '"etag-12-applied"',
        applied_rev: 12,
        'provider-groups': [
          {
            id: 'primary',
            name: 'Primary',
            enabled: true,
            members: [{ kind: spec.expectedTargetKind, id: pinnedStaticId, weight: 1, enabled: true }],
          },
          { id: 'backup', name: 'Backup', enabled: true, members: [] },
        ],
      });
      mocks.extensionsApi.getGroupPolicy
        .mockResolvedValueOnce(emptyPolicy)
        .mockResolvedValueOnce(appliedPolicy);
      mocks.extensionsApi.saveGroupPolicy.mockRejectedValueOnce(
        Object.assign(new Error('HTTP 412 precondition_failed'), {
          status: 412,
          code: 'precondition_failed',
        })
      );

      // Clicking "核对保存结果" verifies pinned static_id without re-creating, runs Step 2 once,
      // observes 412 + already-applied policy on readback, and completes cleanly!
      await act(async () => {
        await findButtonByText(renderer.root, '核对保存结果').props.onClick();
      });
      await flush();

      expect(spec.getCreateSpy()).toHaveBeenCalledTimes(1);
      expect(spec.getUpdateSpy()).not.toHaveBeenCalled();
      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(1);
      expect(mocks.navigate).toHaveBeenCalledWith('/ai-providers', { replace: true });
    }
  );

  it.each(FIVE_PAGE_SPECS)(
    'V04 [$kind]: controlled-Promise pause during Step 2 GET -> unmount, A->B->A switch, and permission revoke/restore issue ZERO stale PUTs and old finally never clears new lock',
    async (spec) => {
      // Scenario A: Pause Step 2 GET, then unmount -> release GET -> ZERO PUTs
      resetDefaults(spec.kind);
      spec.setupMode?.();
      const pausedGetUnmount = createDeferred<GroupPolicyResponse>();
      mocks.extensionsApi.getGroupPolicy
        .mockResolvedValueOnce(makePolicy({ etag: '"etag-10"', applied_rev: 10 }))
        .mockReturnValueOnce(pausedGetUnmount.promise);

      const rendererUnmount = await mount(spec.render());
      await spec.mutateUrl(rendererUnmount, 'https://two.example');
      await act(async () => {
        findGroupCheckbox(rendererUnmount.root, 'Backup').props.onChange({ target: { checked: true } });
      });

      const savePromiseUnmount = findButtonByText(rendererUnmount.root, 'common.save').props.onClick();
      await flush();
      expect(mocks.extensionsApi.getGroupPolicy).toHaveBeenCalledTimes(2);
      expect(mocks.extensionsApi.saveGroupPolicy).not.toHaveBeenCalled();

      await act(async () => {
        rendererUnmount.unmount();
      });
      mountedRenderers.pop();

      pausedGetUnmount.resolve(makePolicy({ etag: '"etag-11"', applied_rev: 11 }));
      await act(async () => {
        await savePromiseUnmount;
      });
      await flush();

      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(0);
      expect(mocks.navigate).not.toHaveBeenCalled();

      // Scenario B: Pause Step 2 GET, switch connection A -> B -> A, start a new save on second A,
      // then release old A GET -> ZERO stale PUTs and old task finally MUST NOT unlock new task!
      resetDefaults(spec.kind);
      spec.setupMode?.();
      const pausedOldAGet = createDeferred<GroupPolicyResponse>();
      const pausedNewAGet = createDeferred<GroupPolicyResponse>();
      mocks.extensionsApi.getGroupPolicy
        .mockResolvedValueOnce(makePolicy({ etag: '"etag-10"', applied_rev: 10 })) // initial A
        .mockReturnValueOnce(pausedOldAGet.promise) // old A Step 2 rebase GET
        .mockResolvedValueOnce(makePolicy({ server_id: 'srv-b', boot_id: 'boot-b', connection_epoch: 5, etag: '"etag-b"' })) // conn B mount
        .mockResolvedValueOnce(makePolicy({ server_id: 'srv-a', boot_id: 'boot-a', connection_epoch: 6, etag: '"etag-a2"' })) // second A mount
        .mockReturnValueOnce(pausedNewAGet.promise); // new A Step 2 rebase GET

      const rendererSwitch = await mount(spec.render());
      await spec.mutateUrl(rendererSwitch, 'https://two.example');
      await act(async () => {
        findGroupCheckbox(rendererSwitch.root, 'Backup').props.onChange({ target: { checked: true } });
      });

      const oldASavePromise = findButtonByText(rendererSwitch.root, 'common.save').props.onClick();
      await flush();

      // Switch A -> B
      mocks.clientEpoch.current = 2;
      mocks.auth = { ...mocks.auth, apiBase: 'https://conn-b.example' };
      mocks.extensionCaps = {
        ...mocks.extensionCaps,
        managerServiceBase: 'https://conn-b.example/api/v2/cpamp',
        serverId: 'srv-b',
        bootId: 'boot-b',
        connectionEpoch: 5,
        connectionEpochStr: '5',
      };
      await act(async () => {
        rendererSwitch.update(spec.render());
      });
      await flush();

      // Switch B -> A (same URL & credentials as original A, but monotonic generation is strictly newer!)
      mocks.clientEpoch.current = 3;
      mocks.auth = { ...mocks.auth, apiBase: 'https://conn-a.example' };
      mocks.extensionCaps = {
        ...mocks.extensionCaps,
        managerServiceBase: 'https://conn-a.example/api/v2/cpamp',
        serverId: 'srv-a',
        bootId: 'boot-a',
        connectionEpoch: 6,
        connectionEpochStr: '6',
      };
      await act(async () => {
        rendererSwitch.update(spec.render());
      });
      await flush();

      // Trigger a NEW save on second A (which pauses on pausedNewAGet, keeping saving=true)
      await act(async () => {
        findGroupCheckbox(rendererSwitch.root, 'Backup').props.onChange({ target: { checked: true } });
      });
      await spec.mutateUrl(rendererSwitch, 'https://three.example');
      const newASavePromise = findButtonByText(rendererSwitch.root, 'common.save').props.onClick();
      await flush();

      // Release OLD A's paused GET now: old task must abort with 0 PUTs AND must NOT unlock new A's save button!
      pausedOldAGet.resolve(makePolicy({ etag: '"etag-old-a"', applied_rev: 11 }));
      await act(async () => {
        await oldASavePromise;
      });
      await flush();

      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(0);
      expect(findButtonByText(rendererSwitch.root, 'common.save').props.disabled).toBe(true);

      // Now finish new A cleanly
      pausedNewAGet.resolve(
        makePolicy({
          server_id: 'srv-a',
          boot_id: 'boot-a',
          connection_epoch: 6,
          etag: '"etag-a2-fresh"',
          applied_rev: 15,
        })
      );
      await act(async () => {
        await newASavePromise;
      });
      await flush();

      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(1);
      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledWith(
        'https://conn-a.example/api/v2/cpamp',
        'secret-key-conn-a-never-in-state',
        expect.objectContaining({
          etag: '"etag-a2-fresh"',
          expected_connection_epoch: 6,
          expected_applied_rev: 15,
        }),
        expect.any(AbortSignal)
      );

      // Scenario C: Permission revoked then restored while Step 2 GET is paused -> ZERO stale PUTs
      await act(async () => {
        rendererSwitch.unmount();
      });
      mountedRenderers.pop();

      resetDefaults(spec.kind);
      spec.setupMode?.();
      const pausedPermGet = createDeferred<GroupPolicyResponse>();
      mocks.extensionsApi.getGroupPolicy
        .mockResolvedValueOnce(makePolicy({ etag: '"etag-10"', applied_rev: 10 }))
        .mockReturnValueOnce(pausedPermGet.promise)
        .mockResolvedValue(makePolicy({ etag: '"etag-11"', applied_rev: 11 }));

      const rendererPerm = await mount(spec.render());
      await spec.mutateUrl(rendererPerm, 'https://two.example');
      await act(async () => {
        findGroupCheckbox(rendererPerm.root, 'Backup').props.onChange({ target: { checked: true } });
      });

      const permSavePromise = findButtonByText(rendererPerm.root, 'common.save').props.onClick();
      await flush();

      // Revoke permission (allowed_actions removes group_write), then restore it
      mocks.extensionCaps = { ...mocks.extensionCaps, canWriteGroupPolicy: false, writable: false };
      await act(async () => {
        rendererPerm.update(spec.render());
      });
      mocks.extensionCaps = { ...mocks.extensionCaps, canWriteGroupPolicy: true, writable: true };
      await act(async () => {
        rendererPerm.update(spec.render());
      });

      pausedPermGet.resolve(makePolicy({ etag: '"etag-11"', applied_rev: 11 }));
      await act(async () => {
        await permSavePromise;
      });
      await flush();

      expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(0);
      expect(mocks.navigate).not.toHaveBeenCalled();
    }
  );

  it('V05: late PUT response after connection switch never pollutes new connection or triggers navigation', async () => {
    resetDefaults('openai');
    const pausedPut = createDeferred<GroupPolicyResponse>();
    mocks.extensionsApi.saveGroupPolicy.mockReturnValueOnce(pausedPut.promise);

    const renderer = await mount(createElement(AiProvidersOpenAIEditLayout));
    await act(async () => {
      findGroupCheckbox(renderer.root, 'Backup').props.onChange({ target: { checked: true } });
    });

    const savePromise = findButtonByText(renderer.root, 'common.save').props.onClick();
    await flush();
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(1);

    // Switch connection while PUT is in flight
    mocks.clientEpoch.current = 2;
    mocks.auth = { ...mocks.auth, apiBase: 'https://conn-b.example' };
    mocks.extensionCaps = {
      ...mocks.extensionCaps,
      managerServiceBase: 'https://conn-b.example/api/v2/cpamp',
      serverId: 'srv-b',
      bootId: 'boot-b',
      connectionEpoch: 9,
      connectionEpochStr: '9',
    };
    mocks.extensionsApi.getGroupPolicy.mockResolvedValueOnce(
      makePolicy({
        server_id: 'srv-b',
        boot_id: 'boot-b',
        connection_epoch: 9,
        etag: '"etag-b-1"',
        'provider-groups': [{ id: 'conn-b-only', name: 'ConnBOnly', enabled: true, members: [] }],
      })
    );
    await act(async () => {
      renderer.update(createElement(AiProvidersOpenAIEditLayout));
    });
    await flush();

    // Old PUT finishes late -> MUST NOT show success notification or navigate away from Conn B!
    pausedPut.resolve(makePolicy({ etag: '"etag-old-applied"', applied_rev: 11 }));
    await act(async () => {
      await savePromise;
    });
    await flush();

    expect(mocks.navigate).not.toHaveBeenCalled();
    expect(mocks.showNotification).not.toHaveBeenCalledWith(expect.anything(), 'success');
    expect(findGroupCheckbox(renderer.root, 'ConnBOnly')).toBeDefined();
  });

  it('V03 + V32: Dual-runtime precondition branching (Full Web vs Panel Lite), JS safe-integer guard, and old Manager / old CPA compatibility', async () => {
    // 1. Full Web capability gating strictly requires Manager `allowed_actions` containing `group_write`
    expect(
      resolveCanWriteGroupPolicyForRuntime('full_web', {
        supported: true,
        writable: true,
        server_id: 'srv-1',
        boot_id: 'boot-1',
        capabilities: ['group_routing_v1', 'group_binding_guard_v1'],
        // Omitted allowed_actions (old Manager) -> MUST disable writes!
      })
    ).toBe(false);

    expect(
      resolveCanWriteGroupPolicyForRuntime('full_web', {
        supported: true,
        writable: true,
        server_id: 'srv-1',
        boot_id: 'boot-1',
        capabilities: ['group_routing_v1'], // Old CPA missing group_binding_guard_v1
        allowed_actions: ['group_write'],
      })
    ).toBe(false);

    expect(
      resolveCanWriteGroupPolicyForRuntime('full_web', {
        supported: true,
        writable: true,
        server_id: 'srv-1',
        boot_id: 'boot-1',
        capabilities: ['group_routing_v1', 'group_binding_guard_v1'],
        allowed_actions: ['group_write'],
      })
    ).toBe(true);

    // 2. Panel Lite gates on CPA `group_binding_guard_v1` + persisted server_id/boot_id
    //    and NEVER requires Manager-only `allowed_actions` or `connection_epoch`.
    expect(
      resolveCanWriteGroupPolicyForRuntime('panel_lite', {
        supported: true,
        writable: true,
        server_id: 'srv-cpa',
        boot_id: 'boot-cpa',
        identity_persisted: true,
        capabilities: ['group_routing_v1', 'group_binding_guard_v1'],
      })
    ).toBe(true);

    expect(
      resolveCanWriteGroupPolicyForRuntime('panel_lite', {
        supported: true,
        writable: true,
        server_id: 'srv-cpa',
        boot_id: 'boot-cpa',
        identity_persisted: true,
        capabilities: ['group_routing_v1'], // Old CPA missing group_binding_guard_v1
      })
    ).toBe(false);

    // 3. Full Web preconditions accept lossless decimal string > Number.MAX_SAFE_INTEGER
    //    and reject raw JS numbers exceeding Number.MAX_SAFE_INTEGER.
    const unsafeNum = parseWireUint64('expected_connection_epoch', Number.MAX_SAFE_INTEGER + 1);
    expect(unsafeNum.ok).toBe(false);
    if (!unsafeNum.ok) {
      expect(unsafeNum.code).toBe('unsafe_integer_precondition');
    }

    const losslessLarge = validateAndBuildGroupPolicyPreconditions({
      runtimeMode: 'full_web',
      policy: makePolicy({
        etag: '"etag-large"',
        connection_epoch: undefined,
        connection_epoch_str: '9007199254740993',
        applied_rev: 0,
        applied_rev_str: '9007199254740995',
      }),
      bindings: [
        {
          kind: 'provider',
          static_id: 'p_a',
          expected_binding_rev: 'rev-a-1',
        },
      ],
    });
    expect(losslessLarge.expected_connection_epoch).toBe('9007199254740993');
    expect(losslessLarge.expected_applied_rev).toBe('9007199254740995');

    // Weak ETag rejected client-side before sending PUT
    expect(() =>
      validateAndBuildGroupPolicyPreconditions({
        runtimeMode: 'full_web',
        policy: makePolicy({ etag: 'W/"weak-etag"' }),
      })
    ).toThrow(ProviderGroupBindingConflictError);

    // 4. Panel Lite commit uses saveDirectCpaGroupPolicy with 4 CPA native preconditions ONLY
    //    (no expected_connection_epoch, no Manager URL) and real target kind.
    mocks.extensionsApi.saveDirectCpaGroupPolicy.mockResolvedValueOnce(
      makePolicy({ etag: '"etag-cpa-2"', applied_rev: 11 })
    );
    await commitProviderGroupBindings({
      runtimeMode: 'panel_lite',
      managerServiceBase: '',
      managementKey: 'cpa-admin-key',
      policy: {
        status: 'ok',
        server_id: 'srv-cpa',
        boot_id: 'boot-cpa',
        applied_rev: 10,
        etag: '"etag-cpa-1"',
        'provider-groups': [{ id: 'primary', name: 'Primary', enabled: true, members: [] }],
        'group-routing': { enabled: true, 'unbound-policy': 'default' },
      },
      providerKind: 'codex',
      targetKind: 'key',
      staticId: 'p_codex_1',
      expectedBindingRev: 'rev-codex-1',
      providerName: 'Codex Alias',
      selectedGroupIds: ['primary'],
    });

    expect(mocks.extensionsApi.saveGroupPolicy).not.toHaveBeenCalled();
    expect(mocks.extensionsApi.saveDirectCpaGroupPolicy).toHaveBeenCalledTimes(1);
    const directPayload = mocks.extensionsApi.saveDirectCpaGroupPolicy.mock.calls[0][0];
    expect(directPayload).toEqual(
      expect.objectContaining({
        etag: '"etag-cpa-1"',
        expected_server_id: 'srv-cpa',
        expected_boot_id: 'boot-cpa',
        expected_applied_rev: 10,
        provider_bindings: [
          {
            kind: 'key',
            static_id: 'p_codex_1',
            expected_binding_rev: 'rev-codex-1',
          },
        ],
      })
    );
    expect(directPayload.expected_connection_epoch).toBeUndefined();

    // 5. Missing expected_binding_rev and duplicate targets in catalog are rejected before PUT
    mocks.extensionsApi.getRoutingTargets.mockResolvedValueOnce({
      status: 'ok',
      server_id: 'srv-a',
      boot_id: 'boot-a',
      applied_rev: 10,
      targets: [
        {
          target_id: 'p_dup',
          static_id: 'p_dup',
          target_kind: 'provider',
          provider: 'openai-compatibility',
          display_name: 'Dup1',
          binding_rev: 'rev-1',
          disabled: false,
          available: true,
        },
        {
          target_id: 'p_dup',
          static_id: 'p_dup',
          target_kind: 'provider',
          provider: 'openai-compatibility',
          display_name: 'Dup2',
          binding_rev: 'rev-2',
          disabled: false,
          available: true,
        },
      ],
    });
    await expect(
      commitProviderGroupBindingsWithRebase({
        runtimeMode: 'full_web',
        managerServiceBase: 'https://conn-a.example/api/v2/cpamp',
        managementKey: 'secret',
        initialPolicy: makePolicy(),
        initialGroupIds: [],
        selectedGroupIds: ['primary'],
        providerKind: 'openai',
        staticId: 'p_dup',
      })
    ).rejects.toMatchObject({ reason: 'ambiguous_target' });
    expect(mocks.extensionsApi.saveGroupPolicy).not.toHaveBeenCalled();
  });

  it('V02 legacy identity backfill: existing record without static_id performs standalone backfill, verifies readback + catalog, then binds group', async () => {
    resetDefaults('openai');
    const legacyNoId: OpenAIProviderConfig = {
      name: 'LegacyNoId',
      baseUrl: 'https://legacy.example/v1',
      apiKeyEntries: [{ apiKey: 'sk-legacy' }],
      models: [{ name: 'gpt-4o' }],
    };
    mocks.config.openaiCompatibility = [legacyNoId];
    mocks.providersApi.getOpenAIProviders.mockResolvedValueOnce([legacyNoId]);

    let backfilledPayload: OpenAIProviderConfig | undefined;
    mocks.providersApi.updateOpenAIProvider.mockImplementationOnce(
      async (_name: string, _index: number, payload: OpenAIProviderConfig) => {
        backfilledPayload = payload;
      }
    );
    mocks.providersApi.getOpenAIProviders.mockImplementation(async () =>
      backfilledPayload ? [backfilledPayload] : [legacyNoId]
    );
    mocks.extensionsApi.getRoutingTargets.mockImplementation(async () =>
      makeTargets(
        'openai',
        backfilledPayload?.id
          ? [{ static_id: backfilledPayload.id, name: 'LegacyNoId', binding_rev: 'rev-legacy-1' }]
          : []
      )
    );
    mocks.extensionsApi.getGroupPolicy
      .mockResolvedValueOnce(
        makePolicy({
          etag: '"etag-10"',
          applied_rev: 10,
          'provider-groups': [
            { id: 'primary', name: 'Primary', enabled: true, members: [] },
            { id: 'backup', name: 'Backup', enabled: true, members: [] },
          ],
        })
      )
      .mockResolvedValueOnce(
        makePolicy({
          etag: '"etag-11-after-backfill"',
          applied_rev: 11,
          'provider-groups': [
            { id: 'primary', name: 'Primary', enabled: true, members: [] },
            { id: 'backup', name: 'Backup', enabled: true, members: [] },
          ],
        })
      );

    const renderer = await mount(createElement(AiProvidersOpenAIEditLayout));
    // Only group changed (provider form untouched), but legacy record has NO static_id -> must backfill first!
    await act(async () => {
      findGroupCheckbox(renderer.root, 'Primary').props.onChange({ target: { checked: true } });
    });
    await act(async () => {
      await findButtonByText(renderer.root, 'common.save').props.onClick();
    });
    await flush();

    expect(mocks.providersApi.updateOpenAIProvider).toHaveBeenCalledTimes(1);
    expect(backfilledPayload?.id).toMatch(/^p_legacynoid_/);
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledTimes(1);
    expect(mocks.extensionsApi.saveGroupPolicy).toHaveBeenCalledWith(
      'https://conn-a.example/api/v2/cpamp',
      'secret-key-conn-a-never-in-state',
      expect.objectContaining({
        etag: '"etag-11-after-backfill"',
        expected_applied_rev: 11,
        provider_bindings: [
          expect.objectContaining({
            kind: 'provider',
            static_id: backfilledPayload!.id,
            expected_binding_rev: 'rev-legacy-1',
            name: 'LegacyNoId',
          }),
        ],
      }),
      expect.any(AbortSignal)
    );
  });

  it('S2 secret scrubbing: plaintext managementKey never appears in rendered DOM or staged-save state', async () => {
    resetDefaults('openai');
    const renderer = await mount(createElement(AiProvidersOpenAIEditLayout));
    const serializedTree = JSON.stringify(renderer.toJSON());
    expect(serializedTree).not.toContain('secret-key-conn-a-never-in-state');
  });
});
