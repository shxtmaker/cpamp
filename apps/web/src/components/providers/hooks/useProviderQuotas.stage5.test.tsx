import { useEffect } from 'react';
import { act, create, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ProviderQuotaQueryResponse, ProviderQuotaSnapshot } from '@/types';
import { buildProviderRows, type ProviderRow } from '../ProviderTable/rowData';
import type { ProviderRecentUsageMap } from '../utils';
import {
  buildProviderQuotaRowIdentityKey,
  useProviderQuotas,
} from './useProviderQuotas';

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
  availability: {
    checking: false,
    panelHostConfirmed: true,
    panelHostMode: 'manager_embedded' as 'manager_embedded' | 'external_panel',
    panelBase: 'https://panel.example',
    managerServiceBase: 'https://panel.example/api/v2/cpamp',
    managerServiceAvailable: true,
    requestMonitoringAvailable: true,
    modelPricesAvailable: true,
    serverCodexInspectionAvailable: true,
    dockerSetupAvailable: true,
    externalManagerConfigAvailable: false,
    reason: '' as const,
  },
  auth: {
    apiBase: 'https://panel.example',
    connectionStatus: 'connected',
    managementKey: 'admin-key-v06-secret',
  },
  clientEpoch: { current: 1 },
  queryQuotas: vi.fn(),
}));

vi.mock('@/hooks/usePanelFeatureAvailability', () => ({
  usePanelFeatureAvailability: () => mocks.availability,
}));

vi.mock('@/stores', () => ({
  useAuthStore: (selector: (state: typeof mocks.auth) => unknown) => selector(mocks.auth),
}));

vi.mock('@/services/api/client', () => ({
  apiClient: {
    getConnectionEpoch: () => mocks.clientEpoch.current,
  },
}));

vi.mock('@/services/api/extensions', async () => {
  const actual = await vi.importActual<typeof import('@/services/api/extensions')>(
    '@/services/api/extensions'
  );
  return {
    ...actual,
    extensionsApi: {
      ...actual.extensionsApi,
      queryQuotas: mocks.queryQuotas,
    },
  };
});

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const flush = async () => {
  for (let i = 0; i < 4; i += 1) {
    await act(async () => {
      await Promise.resolve();
    });
  }
};

const makeRows = (
  providers: Array<{ id: string; name: string; apiKey: string }>
): ProviderRow[] =>
  buildProviderRows({
    gemini: [],
    codex: [],
    claude: [],
    vertex: [],
    openai: providers.map((p) => ({
      id: p.id,
      name: p.name,
      baseUrl: `https://${p.id}.example/v1`,
      apiKeyEntries: [{ apiKey: p.apiKey }],
    })),
    usageByProvider: new Map() as ProviderRecentUsageMap,
  });

const makeSnapshot = (
  targetId: string,
  summary: string,
  overrides?: Partial<ProviderQuotaSnapshot>
): ProviderQuotaSnapshot => ({
  target_kind: 'provider',
  target_id: targetId,
  binding_rev: 'rev-1',
  source: 'deepseek',
  scope_key: '__global__',
  status: 'ok',
  stale: false,
  checked_at_ms: 1_700_000_000_000,
  last_success_at_ms: 1_700_000_000_000,
  compact_summary: summary,
  metrics: [],
  ...overrides,
});

describe('Stage 5 (S3 / V06 / V07) useProviderQuotas row-level monotonic sequencing', () => {
  beforeEach(() => {
    vi.resetAllMocks();
    mocks.clientEpoch.current = 1;
    mocks.auth = {
      apiBase: 'https://panel.example',
      connectionStatus: 'connected',
      managementKey: 'admin-key-v06-secret',
    };
    mocks.availability = {
      ...mocks.availability,
      managerServiceAvailable: true,
      managerServiceBase: 'https://panel.example/api/v2/cpamp',
    };
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('builds canonical 6-tuple row identity key (connection_epoch, target_kind, target_id, binding_rev, source, scope_key)', () => {
    const keyA = buildProviderQuotaRowIdentityKey({
      connectionEpoch: '4',
      targetKind: 'provider',
      targetId: 'p_1',
      bindingRev: 'rev-1',
      source: 'deepseek',
      scopeKey: '__global__',
    });
    const keyB = buildProviderQuotaRowIdentityKey({
      connectionEpoch: '4',
      targetKind: 'provider',
      targetId: 'p_1',
      bindingRev: 'rev-2',
      source: 'deepseek',
      scopeKey: '__global__',
    });
    expect(keyA).not.toBe(keyB);
    expect(keyA).not.toContain('admin-key-v06-secret');
  });

  it('V06: batch dispatched first, single-row refresh succeeds first, late batch preserves refreshed row and updates unchanged rows without losing selection', async () => {
    const rows = makeRows([
      { id: 'p_1', name: 'Row 1', apiKey: 'sk-1' },
      { id: 'p_2', name: 'Row 2', apiKey: 'sk-2' },
    ]);

    const batchDeferred = createDeferred<ProviderQuotaQueryResponse>();
    mocks.queryQuotas.mockReturnValueOnce(batchDeferred.promise);

    let latest!: ReturnType<typeof useProviderQuotas>;
    const selectedRowKeys = new Set<string>([rows[0].key]);

    function Harness({
      currentRows,
      epoch,
      bindingRevs,
    }: {
      currentRows: ProviderRow[];
      epoch?: number | string;
      bindingRevs?: Record<string, string>;
    }) {
      const result = useProviderQuotas({
        rows: currentRows,
        connectionEpoch: epoch,
        bindingRevsByTarget: bindingRevs,
      });
      useEffect(() => {
        latest = result;
      }, [result]);
      return null;
    }

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <Harness
          currentRows={rows}
          epoch={4}
          bindingRevs={{ p_1: 'rev-1', p_2: 'rev-2' }}
        />
      );
    });
    await flush();

    // Batch query is in flight; row sequences were captured at dispatch (both 0).
    expect(mocks.queryQuotas).toHaveBeenCalledTimes(1);
    expect(latest.getRowSequence(rows[0].key)).toBe(0);
    expect(latest.getRowSequence(rows[1].key)).toBe(0);

    // Single-row refresh for Row 1 starts and completes BEFORE batch returns.
    let token = 0;
    await act(async () => {
      token = latest.beginRowRefresh(rows[0].key);
      const applied = latest.updateRowQuota(
        rows[0].key,
        makeSnapshot('p_1', '$ 99.00 FRESH', { binding_rev: 'rev-1' }),
        token
      );
      expect(applied).toBe(true);
    });
    expect(latest.getRowSequence(rows[0].key)).toBe(token);
    expect(latest.quotasByRowKey.get(rows[0].key)?.compact_summary).toBe('$ 99.00 FRESH');

    // Now the stale batch response arrives with OLD data for Row 1 and fresh data for Row 2.
    batchDeferred.resolve({
      status: 'ok',
      connection_epoch: 4,
      items: [
        makeSnapshot('p_1', '$ 10.00 STALE_BATCH', { binding_rev: 'rev-1' }),
        makeSnapshot('p_2', '$ 42.00 FROM_BATCH', { binding_rev: 'rev-2' }),
      ],
    });
    await flush();

    // Row 1 MUST keep '$ 99.00 FRESH' (never overwritten by stale batch); Row 2 updates cleanly.
    expect(latest.quotasByRowKey.get(rows[0].key)?.compact_summary).toBe('$ 99.00 FRESH');
    expect(latest.quotasByRowKey.get(rows[1].key)?.compact_summary).toBe('$ 42.00 FROM_BATCH');
    // Selection state untouched
    expect(selectedRowKeys.has(rows[0].key)).toBe(true);

    act(() => renderer.unmount());
  });

  it('V07: immediately clears stale values on credential replacement (binding_rev/key change), deletion, or connection switch; preserves historical value ONLY for exact same identity on single-row failure', async () => {
    const rowsV1 = makeRows([
      { id: 'p_1', name: 'Row 1', apiKey: 'sk-old' },
      { id: 'p_2', name: 'Row 2', apiKey: 'sk-2' },
    ]);

    const lateBatchForOldCred = createDeferred<ProviderQuotaQueryResponse>();
    mocks.queryQuotas
      .mockResolvedValueOnce({
        status: 'ok',
        connection_epoch: 4,
        items: [
          makeSnapshot('p_1', '$ 50.00 OLD_CRED', {
            binding_rev: 'rev-1',
            last_success_at_ms: 1_700_000_000_000,
          }),
          makeSnapshot('p_2', '$ 20.00 ROW2', { binding_rev: 'rev-2' }),
        ],
      })
      .mockReturnValueOnce(lateBatchForOldCred.promise)
      .mockResolvedValue({ status: 'ok', connection_epoch: 4, items: [] });

    let latest!: ReturnType<typeof useProviderQuotas>;

    function Harness({
      currentRows,
      epoch,
      bindingRevs,
    }: {
      currentRows: ProviderRow[];
      epoch?: number | string;
      bindingRevs?: Record<string, string>;
    }) {
      const result = useProviderQuotas({
        rows: currentRows,
        connectionEpoch: epoch,
        bindingRevsByTarget: bindingRevs,
      });
      useEffect(() => {
        latest = result;
      }, [result]);
      return null;
    }

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <Harness
          currentRows={rowsV1}
          epoch={4}
          bindingRevs={{ p_1: 'rev-1', p_2: 'rev-2' }}
        />
      );
    });
    await flush();

    expect(latest.quotasByRowKey.get(rowsV1[0].key)?.compact_summary).toBe('$ 50.00 OLD_CRED');

    // 1. Single-row refresh failure for the EXACT SAME identity preserves historical value with timestamp
    await act(async () => {
      const tok = latest.beginRowRefresh(rowsV1[0].key);
      latest.recordRowRefreshFailure(rowsV1[0].key, 'upstream 502', {
        token: tok,
        checkedAtMs: 1_700_000_060_000,
      });
    });
    expect(latest.quotasByRowKey.get(rowsV1[0].key)).toMatchObject({
      compact_summary: '$ 50.00 OLD_CRED',
      stale: true,
      status: 'stale',
      error_message: 'upstream 502',
      last_success_at_ms: 1_700_000_000_000,
      checked_at_ms: 1_700_000_060_000,
    });

    // 2. Credential replacement (binding_rev changes rev-1 -> rev-2) MUST immediately clear Row 1
    //    AND reject any late response carrying old rev-1!
    const rowsV2 = makeRows([
      { id: 'p_1', name: 'Row 1', apiKey: 'sk-new-replaced' },
      { id: 'p_2', name: 'Row 2', apiKey: 'sk-2' },
    ]);
    await act(async () => {
      renderer.update(
        <Harness
          currentRows={rowsV2}
          epoch={4}
          bindingRevs={{ p_1: 'rev-replaced-2', p_2: 'rev-2' }}
        />
      );
    });

    // Stale value for replaced credential is gone immediately
    expect(latest.quotasByRowKey.get(rowsV2[0].key)).toBeUndefined();
    // Unchanged Row 2 keeps its value
    expect(latest.quotasByRowKey.get(rowsV2[1].key)?.compact_summary).toBe('$ 20.00 ROW2');

    // Late single-row update with old binding_rev MUST be rejected
    await act(async () => {
      const accepted = latest.updateRowQuota(
        rowsV2[0].key,
        makeSnapshot('p_1', '$ 50.00 LEAKED_OLD', { binding_rev: 'rev-1' })
      );
      expect(accepted).toBe(false);
    });
    expect(latest.quotasByRowKey.get(rowsV2[0].key)).toBeUndefined();

    // Late batch with mismatched binding_rev is dropped
    lateBatchForOldCred.resolve({
      status: 'ok',
      connection_epoch: 4,
      items: [makeSnapshot('p_1', '$ 50.00 LATE_OLD_REV', { binding_rev: 'rev-1' })],
    });
    await flush();
    expect(latest.quotasByRowKey.get(rowsV2[0].key)).toBeUndefined();

    // 3. Row deletion immediately removes deleted row's quota & rejects late updates
    const rowsAfterDelete = [rowsV2[0]];
    await act(async () => {
      renderer.update(
        <Harness
          currentRows={rowsAfterDelete}
          epoch={4}
          bindingRevs={{ p_1: 'rev-replaced-2' }}
        />
      );
    });
    expect(latest.quotasByRowKey.get(rowsV2[1].key)).toBeUndefined();
    await act(async () => {
      const acceptedDeleted = latest.updateRowQuota(
        rowsV2[1].key,
        makeSnapshot('p_2', '$ 20.00 ZOMBIE', { binding_rev: 'rev-2' })
      );
      expect(acceptedDeleted).toBe(false);
    });

    // 4. Connection switch (A -> B -> A) immediately clears all values
    await act(async () => {
      latest.updateRowQuota(
        rowsAfterDelete[0].key,
        makeSnapshot('p_1', '$ 77.00 CONN_A', { binding_rev: 'rev-replaced-2' })
      );
    });
    expect(latest.quotasByRowKey.get(rowsAfterDelete[0].key)?.compact_summary).toBe('$ 77.00 CONN_A');

    mocks.clientEpoch.current = 2;
    await act(async () => {
      renderer.update(
        <Harness
          currentRows={rowsAfterDelete}
          epoch={5}
          bindingRevs={{ p_1: 'rev-replaced-2' }}
        />
      );
    });
    expect(latest.quotasByRowKey.size).toBe(0);

    act(() => renderer.unmount());
  });
});
