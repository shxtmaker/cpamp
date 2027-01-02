import { useEffect } from 'react';
import { act, create, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { buildProviderRows } from '../ProviderTable/rowData';
import type { ProviderRecentUsageMap } from '../utils';
import {
  getLatestCapabilitySnapshot,
  resetExtensionCapabilitiesCacheForTests,
  useExtensionCapabilities,
  useExtensionCapabilitiesSnapshot,
} from './useExtensionCapabilities';
import { useProviderQuotas } from './useProviderQuotas';
import {
  isV8OpenAIKeyHeadersSupported,
  setV8OpenAIKeyHeadersSupported,
  UNSUPPORTED_CAPABILITIES_RESPONSE,
} from '@/services/api/extensions';

const mocks = vi.hoisted(() => ({
  availability: {
    checking: false,
    panelHostConfirmed: true,
    panelHostMode: 'external_panel' as 'manager_embedded' | 'external_panel',
    panelBase: 'http://cpa.local:8317',
    managerServiceBase: '',
    managerServiceAvailable: false,
    requestMonitoringAvailable: false,
    modelPricesAvailable: false,
    serverCodexInspectionAvailable: false,
    dockerSetupAvailable: false,
    externalManagerConfigAvailable: false,
    reason: 'service_not_configured' as const,
  },
  auth: {
    connectionStatus: 'connected',
    apiBase: 'http://cpa.local:8317',
    managementKey: 'admin-key',
  },
  getCapabilities: vi.fn(),
  getDirectCpaCapabilities: vi.fn(),
  queryQuotas: vi.fn(),
}));

vi.mock('@/hooks/usePanelFeatureAvailability', () => ({
  usePanelFeatureAvailability: () => mocks.availability,
}));

vi.mock('@/stores', () => ({
  useAuthStore: (selector: (state: typeof mocks.auth) => unknown) => selector(mocks.auth),
}));

vi.mock('@/services/api/extensions', async () => {
  const actual = await vi.importActual<typeof import('@/services/api/extensions')>(
    '@/services/api/extensions'
  );
  return {
    ...actual,
    extensionsApi: {
      ...actual.extensionsApi,
      getCapabilities: mocks.getCapabilities,
      getDirectCpaCapabilities: mocks.getDirectCpaCapabilities,
      queryQuotas: mocks.queryQuotas,
    },
  };
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const flush = async () => {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
  });
};

describe('Panel Lite vs Full Web extension gating', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    resetExtensionCapabilitiesCacheForTests();
    mocks.auth = {
      connectionStatus: 'connected',
      apiBase: 'http://cpa.local:8317',
      managementKey: 'admin-key',
    };
    mocks.availability = {
      checking: false,
      panelHostConfirmed: true,
      panelHostMode: 'external_panel',
      panelBase: 'http://cpa.local:8317',
      managerServiceBase: '',
      managerServiceAvailable: false,
      requestMonitoringAvailable: false,
      modelPricesAvailable: false,
      serverCodexInspectionAvailable: false,
      dockerSetupAvailable: false,
      externalManagerConfigAvailable: false,
      reason: 'service_not_configured',
    };
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('fires zero extension or quota background requests in Panel Lite mode', async () => {
    const rows = buildProviderRows({
      gemini: [],
      codex: [],
      claude: [],
      vertex: [],
      openai: [
        { id: 'p_1', name: 'Site A', baseUrl: 'https://a.example/v1', apiKeyEntries: [{ apiKey: 'k1' }] },
        { id: 'p_2', name: 'Site B', baseUrl: 'https://b.example/v1', apiKeyEntries: [{ apiKey: 'k2' }] },
      ],
      usageByProvider: new Map() as ProviderRecentUsageMap,
    });

    const snapshot: {
      caps: ReturnType<typeof useExtensionCapabilities> | null;
      quotas: ReturnType<typeof useProviderQuotas> | null;
    } = { caps: null, quotas: null };

    function Harness({
      onUpdate,
    }: {
      onUpdate: (
        caps: ReturnType<typeof useExtensionCapabilities>,
        quotas: ReturnType<typeof useProviderQuotas>
      ) => void;
    }) {
      const caps = useExtensionCapabilities();
      const quotas = useProviderQuotas({ rows });
      useEffect(() => {
        onUpdate(caps, quotas);
      }, [caps, onUpdate, quotas]);
      return null;
    }

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <Harness
          onUpdate={(caps, quotas) => {
            snapshot.caps = caps;
            snapshot.quotas = quotas;
          }}
        />
      );
    });
    await flush();

    expect(mocks.getCapabilities).not.toHaveBeenCalled();
    expect(mocks.queryQuotas).not.toHaveBeenCalled();
    expect(snapshot.caps?.managerServiceAvailable).toBe(false);
    expect(snapshot.caps?.hasGroupRoutingV1).toBe(false);
    expect(snapshot.caps?.hasKeyHeadersV1).toBe(false);
    expect(snapshot.quotas?.quotasByRowKey.size).toBe(0);

    act(() => renderer.unmount());
  });

  it('queries all visible providers in ONE batch POST in Full Web mode', async () => {
    mocks.availability = {
      ...mocks.availability,
      panelHostMode: 'manager_embedded',
      managerServiceAvailable: true,
      managerServiceBase: 'https://panel.example/ctrl/api/v2/cpamp',
    };
    mocks.getCapabilities.mockResolvedValue({
      status: 'ok',
      supported: true,
      writable: true,
      capabilities: ['group_routing_v1', 'quota_read_v1', 'key_headers_v1'],
    });
    mocks.queryQuotas.mockResolvedValue({
      status: 'ok',
      items: [
        {
          target_kind: 'provider',
          target_id: 'p_1',
          source: 'deepseek',
          status: 'ok',
          stale: false,
          compact_summary: '¥ 128.50',
          metrics: [],
        },
        {
          target_kind: 'provider',
          target_id: 'p_2',
          source: 'subscription',
          status: 'ok',
          stale: false,
          compact_summary: '1,420 积分',
          metrics: [],
        },
      ],
    });

    const rows = buildProviderRows({
      gemini: [],
      codex: [],
      claude: [],
      vertex: [],
      openai: [
        { id: 'p_1', name: 'DeepSeek', baseUrl: 'https://api.deepseek.com/v1', apiKeyEntries: [{ apiKey: 'k1' }] },
        { id: 'p_2', name: 'Qoder', baseUrl: 'https://qoder.example/v1', apiKeyEntries: [{ apiKey: 'k2' }] },
      ],
      usageByProvider: new Map() as ProviderRecentUsageMap,
    });

    const snapshot: {
      caps: ReturnType<typeof useExtensionCapabilities> | null;
      quotas: ReturnType<typeof useProviderQuotas> | null;
    } = { caps: null, quotas: null };

    function Harness({
      onUpdate,
    }: {
      onUpdate: (
        caps: ReturnType<typeof useExtensionCapabilities>,
        quotas: ReturnType<typeof useProviderQuotas>
      ) => void;
    }) {
      const caps = useExtensionCapabilities();
      const quotas = useProviderQuotas({ rows });
      useEffect(() => {
        onUpdate(caps, quotas);
      }, [caps, onUpdate, quotas]);
      return null;
    }

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <Harness
          onUpdate={(caps, quotas) => {
            snapshot.caps = caps;
            snapshot.quotas = quotas;
          }}
        />
      );
    });
    await flush();

    expect(mocks.getCapabilities).toHaveBeenCalledTimes(1);
    expect(mocks.queryQuotas).toHaveBeenCalledTimes(1);
    expect(mocks.queryQuotas).toHaveBeenCalledWith(
      'https://panel.example/ctrl/api/v2/cpamp',
      'admin-key',
      {
        targets: [
          { target_kind: 'provider', target_id: 'p_1' },
          { target_kind: 'provider', target_id: 'p_2' },
        ],
      },
      expect.any(AbortSignal)
    );
    expect(snapshot.caps?.hasGroupRoutingV1).toBe(true);
    expect(snapshot.caps?.hasKeyHeadersV1).toBe(true);
    expect(snapshot.quotas?.quotasByRowKey.get(rows[0].key)?.compact_summary).toBe('¥ 128.50');
    expect(snapshot.quotas?.quotasByRowKey.get(rows[1].key)?.compact_summary).toBe('1,420 积分');

    act(() => renderer.unmount());
  });
});

describe('Connection-scoped 4-state extension capability machine (F06)', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    resetExtensionCapabilitiesCacheForTests();
    mocks.auth = {
      connectionStatus: 'connected',
      apiBase: 'http://cpa-a.local:8317',
      managementKey: 'admin-key-a',
    };
    mocks.availability = {
      checking: false,
      panelHostConfirmed: true,
      panelHostMode: 'manager_embedded',
      panelBase: 'https://panel-a.example/ctrl/api/v2/cpamp',
      managerServiceBase: 'https://panel-a.example/ctrl/api/v2/cpamp',
      managerServiceAvailable: true,
      requestMonitoringAvailable: true,
      modelPricesAvailable: true,
      serverCodexInspectionAvailable: true,
      dockerSetupAvailable: true,
      externalManagerConfigAvailable: false,
      reason: 'service_not_configured',
    };
  });

  afterEach(() => {
    resetExtensionCapabilitiesCacheForTests();
    vi.restoreAllMocks();
  });

  it('transitions loading -> ready and exposes excluded_models_override_v1 & subscription_session_headers_v1', async () => {
    let resolveFetch!: (value: unknown) => void;
    mocks.getCapabilities.mockReturnValueOnce(
      new Promise((resolve) => {
        resolveFetch = resolve;
      })
    );

    const observed: {
      caps: ReturnType<typeof useExtensionCapabilities> | null;
      sub: ReturnType<typeof useExtensionCapabilitiesSnapshot> | null;
    } = { caps: null, sub: null };

    function Harness({
      onUpdate,
    }: {
      onUpdate: (
        caps: ReturnType<typeof useExtensionCapabilities>,
        sub: ReturnType<typeof useExtensionCapabilitiesSnapshot>
      ) => void;
    }) {
      const caps = useExtensionCapabilities();
      const sub = useExtensionCapabilitiesSnapshot();
      useEffect(() => {
        onUpdate(caps, sub);
      }, [caps, onUpdate, sub]);
      return null;
    }

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <Harness
          onUpdate={(caps, sub) => {
            observed.caps = caps;
            observed.sub = sub;
          }}
        />
      );
    });

    // In-flight initial load stays in 'loading' state and keeps capabilities empty.
    expect(observed.caps?.resolutionState).toBe('loading');
    expect(observed.caps?.checking).toBe(true);
    expect(observed.sub?.resolutionState).toBe('loading');
    const capturedScopeToken = observed.caps!.scopeToken;
    expect(capturedScopeToken).toBeTruthy();
    expect(getLatestCapabilitySnapshot(capturedScopeToken)).toMatchObject({
      scopeToken: capturedScopeToken,
      scopeMatched: true,
      resolutionState: 'loading',
    });

    await act(async () => {
      resolveFetch({
        status: 'ok',
        supported: true,
        writable: true,
        capabilities: [
          'key_headers_v1',
          'excluded_models_override_v1',
          'subscription_session_headers_v1',
        ],
      });
      await Promise.resolve();
      await Promise.resolve();
    });

    expect(observed.caps?.resolutionState).toBe('ready');
    expect(observed.caps?.checking).toBe(false);
    expect(observed.caps?.hasKeyHeadersV1).toBe(true);
    expect(observed.caps?.hasExcludedModelsOverrideV1).toBe(true);
    expect(observed.caps?.hasSubscriptionSessionHeadersV1).toBe(true);
    expect(isV8OpenAIKeyHeadersSupported()).toBe(true);
    expect(getLatestCapabilitySnapshot(capturedScopeToken)).toMatchObject({
      scopeToken: capturedScopeToken,
      scopeMatched: true,
      resolutionState: 'ready',
    });
    expect(
      getLatestCapabilitySnapshot(capturedScopeToken).capabilities.has('excluded_models_override_v1')
    ).toBe(true);

    act(() => renderer.unmount());
  });

  it.each([
    ['HTTP 404', Object.assign(new Error('Not Found'), { status: 404 })],
    ['HTTP 501', Object.assign(new Error('Not Implemented'), { status: 501 })],
  ] as const)('maps %s to unsupported state', async (_label, error) => {
    mocks.getCapabilities.mockRejectedValueOnce(error);

    const observed: { caps: ReturnType<typeof useExtensionCapabilities> | null } = { caps: null };
    function Harness({
      onUpdate,
    }: {
      onUpdate: (caps: ReturnType<typeof useExtensionCapabilities>) => void;
    }) {
      const caps = useExtensionCapabilities();
      useEffect(() => {
        onUpdate(caps);
      }, [caps, onUpdate]);
      return null;
    }

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(<Harness onUpdate={(caps) => { observed.caps = caps; }} />);
    });
    await flush();

    expect(observed.caps?.resolutionState).toBe('unsupported');
    expect(observed.caps?.supported).toBe(false);
    expect(observed.caps?.capabilityError).toBeNull();
    expect(getLatestCapabilitySnapshot(observed.caps!.scopeToken).resolutionState).toBe('unsupported');

    act(() => renderer.unmount());
  });

  it.each([
    ['timeout', Object.assign(new Error('timeout of 20000ms exceeded'), { code: 'ECONNABORTED' })],
    ['HTTP 401', Object.assign(new Error('Unauthorized'), { status: 401 })],
    ['HTTP 403', Object.assign(new Error('Forbidden'), { status: 403 })],
    ['HTTP 500', Object.assign(new Error('Internal Server Error'), { status: 500 })],
    ['HTTP 503', Object.assign(new Error('Service Unavailable'), { status: 503 })],
  ] as const)('maps %s to error state and recovers after refresh retry succeeds', async (_label, error) => {
    mocks.getCapabilities.mockRejectedValueOnce(error).mockResolvedValueOnce({
      status: 'ok',
      supported: true,
      writable: true,
      capabilities: ['excluded_models_override_v1'],
    });

    const observed: { caps: ReturnType<typeof useExtensionCapabilities> | null } = { caps: null };
    function Harness({
      onUpdate,
    }: {
      onUpdate: (caps: ReturnType<typeof useExtensionCapabilities>) => void;
    }) {
      const caps = useExtensionCapabilities();
      useEffect(() => {
        onUpdate(caps);
      }, [caps, onUpdate]);
      return null;
    }

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(<Harness onUpdate={(caps) => { observed.caps = caps; }} />);
    });
    await flush();

    expect(observed.caps?.resolutionState).toBe('error');
    expect(observed.caps?.capabilityError).toBeInstanceOf(Error);
    expect(observed.caps?.hasExcludedModelsOverrideV1).toBe(false);
    expect(getLatestCapabilitySnapshot(observed.caps!.scopeToken).resolutionState).toBe('error');

    await act(async () => {
      await observed.caps?.refresh();
    });
    await flush();

    expect(observed.caps?.resolutionState).toBe('ready');
    expect(observed.caps?.capabilityError).toBeNull();
    expect(observed.caps?.hasExcludedModelsOverrideV1).toBe(true);
    expect(getLatestCapabilitySnapshot(observed.caps!.scopeToken).resolutionState).toBe('ready');

    act(() => renderer.unmount());
  });

  it('maps malformed 200 payloads to error state instead of unsupported', async () => {
    mocks.getCapabilities.mockResolvedValueOnce({ malformed: true } as unknown);

    const observed: { caps: ReturnType<typeof useExtensionCapabilities> | null } = { caps: null };
    function Harness({
      onUpdate,
    }: {
      onUpdate: (caps: ReturnType<typeof useExtensionCapabilities>) => void;
    }) {
      const caps = useExtensionCapabilities();
      useEffect(() => {
        onUpdate(caps);
      }, [caps, onUpdate]);
      return null;
    }

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(<Harness onUpdate={(caps) => { observed.caps = caps; }} />);
    });
    await flush();

    expect(observed.caps?.resolutionState).toBe('error');
    expect(observed.caps?.supported).toBe(false);
    expect(getLatestCapabilitySnapshot(observed.caps!.scopeToken).resolutionState).toBe('error');

    act(() => renderer.unmount());
  });

  it('fails closed on refresh error after prior ready state and recovers when retry returns unsupported', async () => {
    mocks.getCapabilities
      .mockResolvedValueOnce({
        status: 'ok',
        supported: true,
        writable: true,
        capabilities: ['key_headers_v1', 'excluded_models_override_v1'],
      })
      .mockRejectedValueOnce(Object.assign(new Error('gateway error'), { status: 502 }))
      .mockResolvedValueOnce({ ...UNSUPPORTED_CAPABILITIES_RESPONSE });

    const observed: { caps: ReturnType<typeof useExtensionCapabilities> | null } = { caps: null };
    function Harness({
      onUpdate,
    }: {
      onUpdate: (caps: ReturnType<typeof useExtensionCapabilities>) => void;
    }) {
      const caps = useExtensionCapabilities();
      useEffect(() => {
        onUpdate(caps);
      }, [caps, onUpdate]);
      return null;
    }

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(<Harness onUpdate={(caps) => { observed.caps = caps; }} />);
    });
    await flush();

    expect(observed.caps?.resolutionState).toBe('ready');
    expect(isV8OpenAIKeyHeadersSupported()).toBe(true);

    await act(async () => {
      await observed.caps?.refresh();
    });
    await flush();

    expect(observed.caps?.resolutionState).toBe('error');
    expect(observed.caps?.hasExcludedModelsOverrideV1).toBe(false);
    expect(isV8OpenAIKeyHeadersSupported()).toBe(false);

    await act(async () => {
      await observed.caps?.refresh();
    });
    await flush();

    expect(observed.caps?.resolutionState).toBe('unsupported');
    expect(observed.caps?.capabilityError).toBeNull();

    act(() => renderer.unmount());
  });

  it('invalidates previous scopeToken on server switch A -> B -> A and blocks stale snapshot checks', async () => {
    let resolveServerB!: (value: unknown) => void;
    mocks.getCapabilities
      .mockResolvedValueOnce({
        status: 'ok',
        supported: true,
        writable: true,
        capabilities: ['excluded_models_override_v1'],
      })
      .mockReturnValueOnce(
        new Promise((resolve) => {
          resolveServerB = resolve;
        })
      )
      .mockResolvedValueOnce({
        status: 'ok',
        supported: true,
        writable: true,
        capabilities: ['excluded_models_override_v1'],
      });

    const observed: { caps: ReturnType<typeof useExtensionCapabilities> | null } = { caps: null };
    function Harness({
      onUpdate,
    }: {
      onUpdate: (caps: ReturnType<typeof useExtensionCapabilities>) => void;
    }) {
      const caps = useExtensionCapabilities();
      useEffect(() => {
        onUpdate(caps);
      }, [caps, onUpdate]);
      return null;
    }

    const handleUpdate = (caps: ReturnType<typeof useExtensionCapabilities>) => {
      observed.caps = caps;
    };

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(<Harness onUpdate={handleUpdate} />);
    });
    await flush();

    const tokenA1 = observed.caps!.scopeToken;
    expect(observed.caps?.resolutionState).toBe('ready');
    expect(getLatestCapabilitySnapshot(tokenA1).scopeMatched).toBe(true);

    // Switch to server B: enters loading state with a brand-new scopeToken.
    mocks.availability = {
      ...mocks.availability,
      managerServiceBase: 'https://panel-b.example/ctrl/api/v2/cpamp',
    };
    await act(async () => {
      renderer.update(<Harness onUpdate={handleUpdate} />);
    });

    const tokenB = observed.caps!.scopeToken;
    expect(tokenB).not.toBe(tokenA1);
    expect(observed.caps?.resolutionState).toBe('loading');
    expect(getLatestCapabilitySnapshot(tokenA1)).toMatchObject({
      scopeToken: tokenB,
      scopeMatched: false,
      resolutionState: 'loading',
    });
    expect(getLatestCapabilitySnapshot(tokenA1).capabilities.size).toBe(0);

    await act(async () => {
      resolveServerB({ ...UNSUPPORTED_CAPABILITIES_RESPONSE });
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(observed.caps?.resolutionState).toBe('unsupported');

    // Switch back to server A: A -> B -> A must allocate a fresh scopeToken != tokenA1.
    mocks.availability = {
      ...mocks.availability,
      managerServiceBase: 'https://panel-a.example/ctrl/api/v2/cpamp',
    };
    await act(async () => {
      renderer.update(<Harness onUpdate={handleUpdate} />);
    });
    await flush();

    const tokenA2 = observed.caps!.scopeToken;
    expect(tokenA2).not.toBe(tokenA1);
    expect(tokenA2).not.toBe(tokenB);
    expect(getLatestCapabilitySnapshot(tokenA1).scopeMatched).toBe(false);
    expect(getLatestCapabilitySnapshot(tokenA2)).toMatchObject({
      scopeMatched: true,
      resolutionState: 'ready',
    });

    act(() => renderer.unmount());
  });

  it('keeps setV8OpenAIKeyHeadersSupported synchronized from one single point across active and disabled consumers', async () => {
    mocks.getCapabilities.mockResolvedValue({
      status: 'ok',
      supported: true,
      writable: true,
      capabilities: ['key_headers_v1', 'excluded_models_override_v1'],
    });

    const observed: {
      active: ReturnType<typeof useExtensionCapabilities> | null;
      secondary: ReturnType<typeof useExtensionCapabilities> | null;
      disabled: ReturnType<typeof useExtensionCapabilities> | null;
    } = { active: null, secondary: null, disabled: null };

    function MultiConsumerHarness({
      onUpdate,
    }: {
      onUpdate: (
        active: ReturnType<typeof useExtensionCapabilities>,
        secondary: ReturnType<typeof useExtensionCapabilities>,
        disabled: ReturnType<typeof useExtensionCapabilities>
      ) => void;
    }) {
      const active = useExtensionCapabilities({ enabled: true });
      const secondary = useExtensionCapabilities({ enabled: true });
      const disabled = useExtensionCapabilities({ enabled: false });
      useEffect(() => {
        onUpdate(active, secondary, disabled);
      }, [active, disabled, onUpdate, secondary]);
      return null;
    }

    setV8OpenAIKeyHeadersSupported(false);

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <MultiConsumerHarness
          onUpdate={(active, secondary, disabled) => {
            observed.active = active;
            observed.secondary = secondary;
            observed.disabled = disabled;
          }}
        />
      );
    });
    await flush();

    // Shared connection cache deduplicates concurrent consumers into one fetch.
    expect(mocks.getCapabilities).toHaveBeenCalledTimes(1);
    expect(observed.active?.hasKeyHeadersV1).toBe(true);
    expect(observed.secondary?.hasKeyHeadersV1).toBe(true);
    expect(observed.active?.scopeToken).toBe(observed.secondary?.scopeToken);
    expect(observed.disabled?.hasKeyHeadersV1).toBe(false);
    // The disabled consumer must NOT overwrite the global key_headers_v1 flag back to false.
    expect(isV8OpenAIKeyHeadersSupported()).toBe(true);

    act(() => renderer.unmount());
  });

  it('supports direct CPA capability probing in Panel Lite mode when opted in', async () => {
    mocks.availability = {
      ...mocks.availability,
      panelHostMode: 'external_panel',
      managerServiceAvailable: false,
      managerServiceBase: '',
    };
    mocks.getDirectCpaCapabilities.mockResolvedValueOnce({
      status: 'ok',
      mode: 'external',
      supported: true,
      writable: true,
      server_id: 'srv-direct',
      boot_id: 'boot-direct',
      capabilities: ['excluded_models_override_v1'],
    });

    const observed: { caps: ReturnType<typeof useExtensionCapabilities> | null } = { caps: null };
    function Harness({
      onUpdate,
    }: {
      onUpdate: (caps: ReturnType<typeof useExtensionCapabilities>) => void;
    }) {
      const caps = useExtensionCapabilities({ allowDirectCpaCapabilities: true });
      useEffect(() => {
        onUpdate(caps);
      }, [caps, onUpdate]);
      return null;
    }

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(<Harness onUpdate={(caps) => { observed.caps = caps; }} />);
    });
    await flush();

    expect(mocks.getDirectCpaCapabilities).toHaveBeenCalledTimes(1);
    expect(observed.caps?.resolutionState).toBe('ready');
    expect(observed.caps?.hasExcludedModelsOverrideV1).toBe(true);

    act(() => renderer.unmount());
  });
});
