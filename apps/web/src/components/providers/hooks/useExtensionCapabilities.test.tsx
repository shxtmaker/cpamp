import { useEffect } from 'react';
import { act, create, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { buildProviderRows } from '../ProviderTable/rowData';
import type { ProviderRecentUsageMap } from '../utils';
import {
  resetExtensionCapabilitiesCacheForTests,
  useExtensionCapabilities,
} from './useExtensionCapabilities';
import { useProviderQuotas } from './useProviderQuotas';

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
    managementKey: 'admin-key',
  },
  getCapabilities: vi.fn(),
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
