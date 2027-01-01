import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ProviderQuotaSnapshot } from '@/types';
import { buildProviderRows } from '../ProviderTable/rowData';
import type { ProviderRecentUsageMap } from '../utils';
import { ProviderQuotaOverviewCard } from './ProviderQuotaOverviewCard';
import { resolveCompactQuotaSummary } from './quotaFormatters';

const mocks = vi.hoisted(() => ({
  queryQuotas: vi.fn(),
  refreshQuota: vi.fn(),
  getQuotaConfig: vi.fn(),
  saveQuotaConfig: vi.fn(),
  saveQuotaSecret: vi.fn(),
  showNotification: vi.fn(),
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: { defaultValue?: string }) => options?.defaultValue ?? key,
  }),
}));

vi.mock('@/services/api/extensions', () => ({
  extensionsApi: {
    queryQuotas: mocks.queryQuotas,
    refreshQuota: mocks.refreshQuota,
    getQuotaConfig: mocks.getQuotaConfig,
    saveQuotaConfig: mocks.saveQuotaConfig,
    saveQuotaSecret: mocks.saveQuotaSecret,
  },
}));

vi.mock('@/stores', () => ({
  useNotificationStore: (
    selector?: (state: { showNotification: typeof mocks.showNotification }) => unknown
  ) => {
    const state = { showNotification: mocks.showNotification };
    return selector ? selector(state) : state;
  },
}));

vi.mock('@/stores/useAuthStore', () => ({
  useAuthStore: (selector: (state: { managementKey: string }) => unknown) =>
    selector({ managementKey: 'admin-key' }),
}));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const extractText = (node: ReactTestInstance): string =>
  node.children
    .map((child) => (typeof child === 'string' || typeof child === 'number' ? String(child) : extractText(child)))
    .join(' ');

const buildSampleRow = () =>
  buildProviderRows({
    gemini: [],
    codex: [],
    claude: [],
    vertex: [],
    openai: [
      {
        id: 'p_openrouter_main',
        name: 'OpenRouter Main',
        baseUrl: 'https://openrouter.ai/api/v1',
        apiKeyEntries: [{ apiKey: 'sk-or-1' }, { apiKey: 'sk-or-2' }],
      },
    ],
    usageByProvider: new Map() as ProviderRecentUsageMap,
  })[0];

const buildSnapshot = (overrides: Partial<ProviderQuotaSnapshot> = {}): ProviderQuotaSnapshot => ({
  target_kind: 'provider',
  target_id: 'p_openrouter_main',
  source: 'subscription',
  status: 'ok',
  stale: false,
  can_sum_keys: false,
  checked_at_ms: Date.now() - 120_000,
  last_success_at_ms: Date.now() - 120_000,
  metrics: [
    {
      key: 'primary_credits',
      label: '主套餐积分',
      kind: 'credits',
      pool: 'primary',
      remaining: '1420',
      total: '2000',
      unit: '积分',
      status: 'ok',
    },
    {
      key: 'addon_pack_1',
      label: '五月加油包',
      kind: 'credits',
      pool: 'addon',
      remaining: '500',
      total: '500',
      unit: '积分',
      expires_at_ms: Date.now() + 86_400_000 * 15,
      status: 'ok',
    },
    {
      key: 'window_5h',
      label: '5h 滚动窗口',
      kind: 'window',
      period: '5h',
      used_percent: 28,
      reset_after_seconds: 7200,
      status: 'ok',
    },
  ],
  key_breakdowns: [
    {
      target_id: 'k1',
      label: 'Key #1',
      status: 'ok',
      metrics: [
        { key: 'k1_bal', kind: 'balance', currency: 'USD', remaining: '10.00', status: 'ok' },
      ],
    },
    {
      target_id: 'k2',
      label: 'Key #2',
      status: 'ok',
      metrics: [
        { key: 'k2_bal', kind: 'balance', currency: 'USD', remaining: '15.50', status: 'ok' },
      ],
    },
  ],
  ...overrides,
});

describe('ProviderQuotaOverviewCard', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mocks.queryQuotas.mockResolvedValue({ status: 'ok', items: [] });
    mocks.getQuotaConfig.mockResolvedValue(null);
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('renders nothing and fires zero requests in Panel Lite mode (managerServiceAvailable=false)', () => {
    const row = buildSampleRow();
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <ProviderQuotaOverviewCard
          row={row}
          managerServiceAvailable={false}
          managerServiceBase=""
        />
      );
    });
    expect(renderer.toJSON()).toBeNull();
    expect(mocks.queryQuotas).not.toHaveBeenCalled();
    act(() => renderer.unmount());
  });

  it('shows friendly read-only trial_hold_uninitialized notice without throwing errors', () => {
    const row = buildSampleRow();
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <ProviderQuotaOverviewCard
          row={row}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          trialHold
        />
      );
    });
    const notice = renderer.root.findByProps({ 'data-testid': 'quota-trial-hold-notice' });
    expect(extractText(notice)).toContain('写冻结');
    expect(mocks.queryQuotas).not.toHaveBeenCalled();
    act(() => renderer.unmount());
  });

  it('displays primary credits, add-on packs, 5h window, and strictly gates summed key totals on can_sum_keys', () => {
    const row = buildSampleRow();
    const nonAdditive = buildSnapshot({ can_sum_keys: false });
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <ProviderQuotaOverviewCard
          row={row}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          initialSnapshot={nonAdditive}
          writable
        />
      );
    });

    const cardText = extractText(renderer.root);
    expect(cardText).toContain('1,420 / 2,000 积分');
    expect(cardText).toContain('五月加油包');
    expect(cardText).toContain('72% 剩余');
    expect(renderer.root.findAllByProps({ 'data-testid': 'quota-key-sum-total' })).toHaveLength(0);
    expect(
      renderer.root.findAllByProps({ 'data-testid': 'quota-key-non-additive-note' })
    ).toHaveLength(1);

    // When can_sum_keys === true, additive key total is displayed
    const additive = buildSnapshot({ can_sum_keys: true });
    act(() => {
      renderer.update(
        <ProviderQuotaOverviewCard
          row={row}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          initialSnapshot={additive}
          writable
        />
      );
    });
    const sumBadge = renderer.root.findByProps({ 'data-testid': 'quota-key-sum-total' });
    expect(extractText(sumBadge)).toContain('$ 25.50');

    act(() => renderer.unmount());
  });

  it('retains last successful snapshot with stale badge on refresh failure and enforces 5s refresh throttle', async () => {
    const row = buildSampleRow();
    const initial = buildSnapshot();
    mocks.refreshQuota.mockRejectedValueOnce(new Error('upstream 502'));

    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <ProviderQuotaOverviewCard
          row={row}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          initialSnapshot={initial}
          writable
        />
      );
    });

    const refreshBtn = () =>
      renderer.root.findByProps({ 'data-testid': 'quota-manual-refresh-btn' });

    await act(async () => {
      await refreshBtn().props.onClick();
    });

    // Previous metrics remain visible + stale badge rendered
    expect(extractText(renderer.root)).toContain('1,420 / 2,000 积分');
    const staleBadge = renderer.root.findByProps({ 'data-testid': 'quota-stale-badge' });
    expect(extractText(staleBadge)).toContain('更新失败 · 上次数据');
    expect(mocks.refreshQuota).toHaveBeenCalledTimes(1);

    // Immediate second click within 5s is throttled
    expect(refreshBtn().props.disabled).toBe(true);
    await act(async () => {
      await refreshBtn().props.onClick();
    });
    expect(mocks.refreshQuota).toHaveBeenCalledTimes(1);

    act(() => renderer.unmount());
  });

  it('sends { target_id, source, secret } to saveQuotaSecret and surfaces secret errors instead of swallowing them', async () => {
    const row = buildSampleRow();
    const initial = buildSnapshot();
    mocks.getQuotaConfig.mockResolvedValue({
      target_kind: 'provider',
      target_id: 'p_openrouter_main',
      source: 'openrouter-account',
      enabled: true,
      poll_interval_sec: 300,
      auto_action: 'none',
    });
    mocks.saveQuotaSecret.mockRejectedValueOnce(
      new Error('source and non-empty secret are required')
    );

    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <ProviderQuotaOverviewCard
          row={row}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          initialSnapshot={initial}
          writable
        />
      );
    });

    const openConfigBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-btn' });
    await act(async () => {
      openConfigBtn.props.onClick();
      await Promise.resolve();
      await Promise.resolve();
    });

    const secretInput = renderer.root.findByProps({ 'data-testid': 'quota-config-secret-input' });
    act(() => {
      secretInput.props.onChange({ target: { value: 'sk-mgmt-secret-1' } });
    });

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    expect(mocks.saveQuotaSecret).toHaveBeenCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-key',
      {
        target_id: 'p_openrouter_main',
        source: 'openrouter-account',
        secret: 'sk-mgmt-secret-1',
      }
    );
    expect(mocks.saveQuotaConfig).not.toHaveBeenCalled();
    expect(mocks.showNotification).toHaveBeenCalledWith(
      expect.stringContaining('source and non-empty secret are required'),
      'error'
    );

    act(() => renderer.unmount());
  });

  it('F10: manual refresh omits hardcoded default binding_rev and surfaces binding_unverified status clearly', async () => {
    const row = buildSampleRow();
    const initial = buildSnapshot();
    const unverifiedSnapshot: ProviderQuotaSnapshot = {
      target_kind: 'provider',
      target_id: 'p_openrouter_main',
      source: 'deepseek',
      status: 'binding_unverified',
      stale: false,
      error_code: 'binding_rev_mismatch',
      error_message: 'catalog binding_rev changed during collection',
      metrics: [],
      lease_badge: null,
    };
    mocks.refreshQuota.mockResolvedValueOnce(unverifiedSnapshot);

    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <ProviderQuotaOverviewCard
          row={row}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          initialSnapshot={initial}
          writable
        />
      );
    });

    const refreshBtn = renderer.root.findByProps({ 'data-testid': 'quota-manual-refresh-btn' });
    await act(async () => {
      await refreshBtn.props.onClick();
    });

    // Manual refresh must NOT pass a hardcoded "default" binding_rev.
    expect(mocks.refreshQuota).toHaveBeenCalledTimes(1);
    const sentRefreshPayload = mocks.refreshQuota.mock.calls[0][2] as Record<string, unknown>;
    expect(sentRefreshPayload).toEqual({
      target_kind: 'provider',
      target_id: 'p_openrouter_main',
    });
    expect(sentRefreshPayload.binding_rev).toBeUndefined();

    // Card displays clear "待核对" badge & detail banner (never swallowing as ok or unconfigured).
    const badge = renderer.root.findByProps({ 'data-testid': 'quota-binding-unverified-badge' });
    expect(extractText(badge)).toContain('待核对');
    const banner = renderer.root.findByProps({ 'data-testid': 'quota-binding-unverified-banner' });
    expect(extractText(banner)).toContain('catalog binding_rev changed during collection');
    expect(renderer.root.findAllByProps({ 'data-testid': 'quota-lease-badge' })).toHaveLength(0);

    // Compact summary formatter also surfaces "待核对" warning pill even when metrics are empty.
    const compact = resolveCompactQuotaSummary(
      unverifiedSnapshot,
      (_key, options) => String(options?.defaultValue ?? _key)
    );
    expect(compact).toMatchObject({
      text: '待核对',
      tone: 'warn',
    });

    act(() => renderer.unmount());
  });

  it('Stage 5 tri-state lease badge renders distinct active, suppressed, binding_mismatch, and unverified states', () => {
    const row = buildSampleRow();
    const cases: Array<{
      name: string;
      lease_badge: ProviderQuotaSnapshot['lease_badge'];
      expectedText: string;
    }> = [
      {
        name: 'active',
        lease_badge: {
          action: 'cooldown',
          source: 'deepseek',
          reason: 'quota_exhausted',
          status: 'active',
          binding_matched: true,
        },
        expectedText: '额度冷却',
      },
      {
        name: 'suppressed',
        lease_badge: {
          action: 'cooldown',
          source: 'deepseek',
          reason: 'quota_exhausted',
          suppressed: true,
          suppressed_reason: 'no_alternative',
          status: 'suppressed',
          binding_matched: true,
        },
        expectedText: '已抑制',
      },
      {
        name: 'binding_mismatch',
        lease_badge: {
          action: 'cooldown',
          source: 'deepseek',
          reason: 'quota_exhausted',
          status: 'binding_mismatch',
          binding_matched: false,
          current_binding_rev: 'rev-live-2',
        },
        expectedText: '绑定不匹配',
      },
      {
        name: 'unverified',
        lease_badge: {
          action: 'deprioritize',
          source: 'deepseek',
          reason: 'quota_low',
          status: 'unverified',
          binding_matched: null,
        },
        expectedText: '待核实',
      },
    ];

    for (const c of cases) {
      let renderer!: ReactTestRenderer;
      act(() => {
        renderer = create(
          <ProviderQuotaOverviewCard
            row={row}
            managerServiceAvailable
            managerServiceBase="https://panel.example/api/v2/cpamp"
            initialSnapshot={buildSnapshot({ lease_badge: c.lease_badge })}
            writable
          />
        );
      });
      const leaseBadge = renderer.root.findByProps({ 'data-testid': 'quota-lease-badge' });
      expect(extractText(leaseBadge), c.name).toContain(c.expectedText);
      act(() => renderer.unmount());
    }
  });
});
