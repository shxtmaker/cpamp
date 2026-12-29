import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  ProviderQuotaConfigItem,
  QuotaConfigSavePayload,
  QuotaConfigSaveResponse,
} from '@/services/api/extensions';
import { ProviderQuotaConfigModal } from './ProviderQuotaConfigModal';

const mocks = vi.hoisted(() => ({
  getQuotaConfigs: vi.fn(),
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
    getQuotaConfigs: mocks.getQuotaConfigs,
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

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const extractText = (node: ReactTestInstance): string =>
  node.children
    .map((child) =>
      typeof child === 'string' || typeof child === 'number' ? String(child) : extractText(child)
    )
    .join(' ');

const flushMicrotasks = async () => {
  await Promise.resolve();
  await Promise.resolve();
};

const renderModal = async (
  overrides: Partial<Parameters<typeof ProviderQuotaConfigModal>[0]> = {}
) => {
  const onClose = overrides.onClose ?? vi.fn();
  const onSaved = overrides.onSaved ?? vi.fn();
  let renderer!: ReactTestRenderer;
  await act(async () => {
    renderer = create(
      <ProviderQuotaConfigModal
        open
        onClose={onClose}
        managerServiceBase="https://panel.example/api/v2/cpamp"
        managementKey="admin-key"
        targetKind="provider"
        targetId="p_openrouter_main"
        providerLabel="OpenRouter Main"
        writable
        onSaved={onSaved}
        {...overrides}
      />
    );
    await flushMicrotasks();
  });
  return { renderer, onClose, onSaved };
};

describe('ProviderQuotaConfigModal (Wave 1: F09, F13)', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mocks.getQuotaConfigs.mockResolvedValue([]);
    mocks.getQuotaConfig.mockResolvedValue(null);
    mocks.saveQuotaSecret.mockResolvedValue({
      secret_ref_id: 'sec_new',
      has_secret: true,
      secret_updated_at_ms: 1700000000000,
    });
    mocks.saveQuotaConfig.mockImplementation(
      async (_base: string, _key: string, payload: QuotaConfigSavePayload) =>
        ({
          ...payload,
          fence_pending: false,
        }) satisfies QuotaConfigSaveResponse
    );
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('F09: switching source to disabled clears enabled/auto_action and sends previous_source & previous_scope_key', async () => {
    const existing: ProviderQuotaConfigItem = {
      target_kind: 'provider',
      target_id: 'p_openrouter_main',
      source: 'deepseek',
      enabled: true,
      poll_interval_sec: 60,
      auto_action: 'cooldown',
      policy_rev: 7,
    };
    mocks.getQuotaConfigs.mockResolvedValueOnce([existing]);

    const { renderer, onClose, onSaved } = await renderModal();

    const sourceSelect = renderer.root.findByProps({ ariaLabel: '查账来源模板' });
    act(() => {
      sourceSelect.props.onChange('disabled');
    });

    const autoActionSelect = renderer.root.findByProps({ ariaLabel: '耗尽自动处置' });
    expect(autoActionSelect.props.value).toBe('none');
    expect(autoActionSelect.props.disabled).toBe(true);

    const toggleCheckbox = renderer.root.findByProps({ type: 'checkbox' });
    expect(toggleCheckbox.props.checked).toBe(false);
    expect(toggleCheckbox.props.disabled).toBe(true);

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    expect(mocks.saveQuotaConfig).toHaveBeenCalledTimes(1);
    const sentPayload = mocks.saveQuotaConfig.mock.calls[0][2] as Record<string, unknown>;
    expect(sentPayload).toMatchObject({
      target_kind: 'provider',
      target_id: 'p_openrouter_main',
      source: 'disabled',
      enabled: false,
      poll_interval_sec: 60,
      auto_action: 'none',
      previous_source: 'deepseek',
      previous_scope_key: '__global__',
    });
    expect(sentPayload.policy_rev).toBeUndefined();
    expect(onSaved).toHaveBeenCalledTimes(1);
    expect(onClose).toHaveBeenCalledTimes(1);

    act(() => renderer.unmount());
  });

  it('F09: switching between two active sources sends previous_source & previous_scope_key and drops stale secret refs', async () => {
    const existing: ProviderQuotaConfigItem = {
      target_kind: 'provider',
      target_id: 'p_openrouter_main',
      source: 'openrouter-account',
      scope_key: 'team-alpha',
      enabled: true,
      poll_interval_sec: 90,
      auto_action: 'cooldown',
      has_secret: true,
      secret_ref_id: 'sec_old_or',
      secret_updated_at_ms: 1700000000000,
    };
    mocks.getQuotaConfigs.mockResolvedValueOnce([existing]);

    const { renderer, onClose } = await renderModal();

    const sourceSelect = renderer.root.findByProps({ ariaLabel: '查账来源模板' });
    act(() => {
      sourceSelect.props.onChange('deepseek');
    });

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    expect(mocks.saveQuotaConfig).toHaveBeenCalledTimes(1);
    const sentPayload = mocks.saveQuotaConfig.mock.calls[0][2] as Record<string, unknown>;
    expect(sentPayload).toMatchObject({
      target_kind: 'provider',
      target_id: 'p_openrouter_main',
      source: 'deepseek',
      scope_key: 'team-alpha',
      enabled: true,
      poll_interval_sec: 90,
      auto_action: 'cooldown',
      previous_source: 'openrouter-account',
      previous_scope_key: 'team-alpha',
    });
    expect(sentPayload.secret_ref_id).toBeUndefined();
    expect(sentPayload.has_secret).toBeUndefined();
    expect(onClose).toHaveBeenCalledTimes(1);

    act(() => renderer.unmount());
  });

  it('F09: displays all legacy multi-row configs (selecting active primary first) and allows per-row disable', async () => {
    const rows: ProviderQuotaConfigItem[] = [
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'disabled',
        scope_key: '__global__',
        enabled: false,
        poll_interval_sec: 300,
        auto_action: 'none',
      },
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'deepseek',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 60,
        auto_action: 'cooldown',
      },
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'moonshot',
        scope_key: 'team-b',
        enabled: true,
        poll_interval_sec: 120,
        auto_action: 'deprioritize',
      },
    ];
    mocks.getQuotaConfigs.mockResolvedValueOnce(rows);

    const { renderer, onClose } = await renderModal();

    // Primary editor selects active deepseek row even though disabled appeared first.
    const sourceSelect = renderer.root.findByProps({ ariaLabel: '查账来源模板' });
    expect(sourceSelect.props.value).toBe('deepseek');

    // Legacy multi-row section renders all 3 rows clearly.
    const legacySection = renderer.root.findByProps({
      'data-testid': 'quota-legacy-configs-section',
    });
    const sectionText = extractText(legacySection);
    expect(sectionText).toContain('DeepSeek');
    expect(sectionText).toContain('Moonshot');
    expect(sectionText).toContain('Disabled');
    expect(sectionText).toContain('team-b');

    expect(
      renderer.root.findAllByProps({
        'data-testid': 'quota-legacy-config-row-disabled-__global__',
      })
    ).toHaveLength(1);
    expect(
      renderer.root.findAllByProps({
        'data-testid': 'quota-legacy-config-row-deepseek-__global__',
      })
    ).toHaveLength(1);
    expect(
      renderer.root.findAllByProps({
        'data-testid': 'quota-legacy-config-row-moonshot-team-b',
      })
    ).toHaveLength(1);

    // Disable secondary legacy moonshot row directly in place.
    const disableMoonshotBtn = renderer.root.findByProps({
      'data-testid': 'quota-legacy-disable-btn-moonshot-team-b',
    });
    await act(async () => {
      await disableMoonshotBtn.props.onClick();
    });

    expect(mocks.saveQuotaConfig).toHaveBeenCalledTimes(1);
    const sentPayload = mocks.saveQuotaConfig.mock.calls[0][2] as Record<string, unknown>;
    expect(sentPayload).toMatchObject({
      target_kind: 'provider',
      target_id: 'p_openrouter_main',
      source: 'moonshot',
      scope_key: 'team-b',
      enabled: false,
      poll_interval_sec: 120,
      auto_action: 'none',
    });
    expect(sentPayload.previous_source).toBeUndefined();
    expect(onClose).not.toHaveBeenCalled();

    // After disabling, moonshot no longer has an active disable button.
    expect(
      renderer.root.findAllByProps({
        'data-testid': 'quota-legacy-disable-btn-moonshot-team-b',
      })
    ).toHaveLength(0);

    act(() => renderer.unmount());
  });

  it('F09: batch control disables all active secondary legacy rows without disturbing primary', async () => {
    const rows: ProviderQuotaConfigItem[] = [
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'deepseek',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 60,
        auto_action: 'cooldown',
      },
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'moonshot',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 120,
        auto_action: 'deprioritize',
      },
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'openrouter',
        scope_key: 'team-c',
        enabled: true,
        poll_interval_sec: 180,
        auto_action: 'none',
      },
    ];
    mocks.getQuotaConfigs.mockResolvedValueOnce(rows);

    const { renderer } = await renderModal();

    const disableAllBtn = renderer.root.findByProps({
      'data-testid': 'quota-legacy-disable-all-btn',
    });
    await act(async () => {
      await disableAllBtn.props.onClick();
    });

    expect(mocks.saveQuotaConfig).toHaveBeenCalledTimes(2);
    expect(mocks.saveQuotaConfig.mock.calls[0][2]).toMatchObject({
      source: 'moonshot',
      scope_key: '__global__',
      enabled: false,
      auto_action: 'none',
    });
    expect(mocks.saveQuotaConfig.mock.calls[1][2]).toMatchObject({
      source: 'openrouter',
      scope_key: 'team-c',
      enabled: false,
      auto_action: 'none',
    });

    // Batch button disappears once all secondary rows are disabled.
    expect(
      renderer.root.findAllByProps({ 'data-testid': 'quota-legacy-disable-all-btn' })
    ).toHaveLength(0);

    act(() => renderer.unmount());
  });

  it('F09: surfaces fence_pending verification status cleanly and updates baseline without closing modal', async () => {
    const existing: ProviderQuotaConfigItem = {
      target_kind: 'provider',
      target_id: 'p_openrouter_main',
      source: 'deepseek',
      scope_key: '__global__',
      enabled: true,
      poll_interval_sec: 60,
      auto_action: 'cooldown',
    };
    mocks.getQuotaConfigs.mockResolvedValueOnce([existing]);
    mocks.saveQuotaConfig.mockResolvedValueOnce({
      target_kind: 'provider',
      target_id: 'p_openrouter_main',
      source: 'disabled',
      scope_key: '__global__',
      enabled: false,
      poll_interval_sec: 60,
      auto_action: 'none',
      fence_pending: true,
      fence: {
        status: 'pending_reconcile',
        reconcile_status: 'pending_reconcile',
        pending_reconcile: true,
        error_message: 'CPA gateway unreachable',
      },
      disabled_configs: [
        {
          ...existing,
          enabled: false,
          auto_action: 'none',
        },
      ],
    });

    const { renderer, onClose, onSaved } = await renderModal();

    const sourceSelect = renderer.root.findByProps({ ariaLabel: '查账来源模板' });
    act(() => {
      sourceSelect.props.onChange('disabled');
    });

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    const fenceBanner = renderer.root.findByProps({
      'data-testid': 'quota-config-fence-pending-banner',
    });
    const bannerText = extractText(fenceBanner);
    expect(bannerText).toContain('撤销待核对');
    expect(bannerText).toContain('CPA gateway unreachable');
    expect(mocks.showNotification).toHaveBeenCalledWith(
      expect.stringContaining('CPA gateway unreachable'),
      'warning'
    );
    expect(onSaved).toHaveBeenCalledTimes(1);
    expect(onClose).not.toHaveBeenCalled();

    // Subsequent save without changing source again does NOT re-send old previous_source=deepseek.
    mocks.saveQuotaConfig.mockResolvedValueOnce({
      target_kind: 'provider',
      target_id: 'p_openrouter_main',
      source: 'disabled',
      scope_key: '__global__',
      enabled: false,
      poll_interval_sec: 60,
      auto_action: 'none',
      fence_pending: false,
    });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    const secondPayload = mocks.saveQuotaConfig.mock.calls[1][2] as Record<string, unknown>;
    expect(secondPayload.previous_source).toBeUndefined();
    expect(secondPayload.fence).toBeUndefined();
    expect(secondPayload.fence_pending).toBeUndefined();
    expect(onClose).toHaveBeenCalledTimes(1);

    act(() => renderer.unmount());
  });

  it('F13: keeps exactly 3 auto-action tiers with alternative-required cooldown wording and guidance', async () => {
    mocks.getQuotaConfigs.mockResolvedValueOnce([
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'deepseek',
        enabled: true,
        poll_interval_sec: 120,
        auto_action: 'cooldown',
      },
    ]);

    const { renderer } = await renderModal();

    const autoActionSelect = renderer.root.findByProps({ ariaLabel: '耗尽自动处置' });
    const options = autoActionSelect.props.options as Array<{ value: string; label: string }>;
    expect(options.map((opt) => opt.value)).toEqual(['none', 'deprioritize', 'cooldown']);
    expect(options.find((opt) => opt.value === 'cooldown')?.label).toBe('冷却切走（有替代时）');

    const hint = renderer.root.findByProps({ 'data-testid': 'quota-config-alternative-hint' });
    expect(extractText(hint)).toContain('健康替代候选');

    act(() => renderer.unmount());
  });

  it('ignores stale getQuotaConfigs response when target changes mid-flight', async () => {
    let resolveFirst!: (rows: ProviderQuotaConfigItem[]) => void;
    const firstPromise = new Promise<ProviderQuotaConfigItem[]>((resolve) => {
      resolveFirst = resolve;
    });
    mocks.getQuotaConfigs
      .mockReturnValueOnce(firstPromise)
      .mockResolvedValueOnce([
        {
          target_kind: 'provider',
          target_id: 'p_second',
          source: 'moonshot',
          enabled: true,
          poll_interval_sec: 120,
          auto_action: 'none',
        },
      ]);

    const onClose = vi.fn();
    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <ProviderQuotaConfigModal
          open
          onClose={onClose}
          managerServiceBase="https://panel.example/api/v2/cpamp"
          managementKey="admin-key"
          targetKind="provider"
          targetId="p_first"
          providerLabel="First Provider"
          writable
        />
      );
      await flushMicrotasks();
    });

    await act(async () => {
      renderer.update(
        <ProviderQuotaConfigModal
          open
          onClose={onClose}
          managerServiceBase="https://panel.example/api/v2/cpamp"
          managementKey="admin-key"
          targetKind="provider"
          targetId="p_second"
          providerLabel="Second Provider"
          writable
        />
      );
      await flushMicrotasks();
    });

    // Late response for p_first arrives after p_second already loaded.
    await act(async () => {
      resolveFirst([
        {
          target_kind: 'provider',
          target_id: 'p_first',
          source: 'deepseek',
          enabled: true,
          poll_interval_sec: 60,
          auto_action: 'cooldown',
        },
      ]);
      await flushMicrotasks();
    });

    const sourceSelect = renderer.root.findByProps({ ariaLabel: '查账来源模板' });
    expect(sourceSelect.props.value).toBe('moonshot');

    act(() => renderer.unmount());
  });

  it('clears previous target config and legacy rows immediately on scope change while new GET is pending', async () => {
    mocks.getQuotaConfigs.mockResolvedValueOnce([
      {
        target_kind: 'provider',
        target_id: 'p_first',
        source: 'openrouter-account',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 60,
        auto_action: 'cooldown',
        account_id: 'acct-first',
        custom_endpoint: 'https://first.example.com',
        has_secret: true,
        secret_ref_id: 'sec_first',
      },
      {
        target_kind: 'provider',
        target_id: 'p_first',
        source: 'moonshot',
        scope_key: 'team-first',
        enabled: true,
        poll_interval_sec: 120,
        auto_action: 'deprioritize',
      },
    ]);

    let resolveSecond!: (rows: ProviderQuotaConfigItem[]) => void;
    const secondPromise = new Promise<ProviderQuotaConfigItem[]>((resolve) => {
      resolveSecond = resolve;
    });
    mocks.getQuotaConfigs.mockReturnValueOnce(secondPromise);

    const onClose = vi.fn();
    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <ProviderQuotaConfigModal
          open
          onClose={onClose}
          managerServiceBase="https://panel.example/api/v2/cpamp"
          managementKey="admin-key"
          targetKind="provider"
          targetId="p_first"
          providerLabel="First Provider"
          writable
        />
      );
      await flushMicrotasks();
    });

    expect(
      renderer.root.findAllByProps({ 'data-testid': 'quota-legacy-configs-section' })
    ).toHaveLength(1);
    expect(renderer.root.findByProps({ ariaLabel: '查账来源模板' }).props.value).toBe(
      'openrouter-account'
    );

    // Switch to p_second while p_second GET is still pending.
    await act(async () => {
      renderer.update(
        <ProviderQuotaConfigModal
          open
          onClose={onClose}
          managerServiceBase="https://panel.example/api/v2/cpamp"
          managementKey="admin-key"
          targetKind="provider"
          targetId="p_second"
          providerLabel="Second Provider"
          writable
        />
      );
      await flushMicrotasks();
    });

    // Previous target's config & legacy rows must be immediately cleared during pending load.
    expect(
      renderer.root.findAllByProps({ 'data-testid': 'quota-legacy-configs-section' })
    ).toHaveLength(0);
    expect(renderer.root.findByProps({ ariaLabel: '查账来源模板' }).props.value).toBe('auto');
    expect(
      renderer.root.findByProps({ label: 'Account / User ID（可选）' }).props.value
    ).toBe('');
    expect(
      renderer.root.findByProps({ label: '自定义站点 Base URL（仅已登记域名）' }).props.value
    ).toBe('');
    expect(
      renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' }).props.disabled
    ).toBe(true);

    // Resolve p_second fetch and verify new data renders cleanly.
    await act(async () => {
      resolveSecond([
        {
          target_kind: 'provider',
          target_id: 'p_second',
          source: 'deepseek',
          scope_key: '__global__',
          enabled: true,
          poll_interval_sec: 180,
          auto_action: 'none',
        },
      ]);
      await flushMicrotasks();
    });

    expect(renderer.root.findByProps({ ariaLabel: '查账来源模板' }).props.value).toBe('deepseek');
    act(() => renderer.unmount());
  });

  it('F09: preserves target row own secret_ref_id/has_secret when switching to an existing serverConfigs row', async () => {
    mocks.getQuotaConfigs.mockResolvedValueOnce([
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'deepseek',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 60,
        auto_action: 'cooldown',
      },
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'zhipu',
        scope_key: '__global__',
        enabled: false,
        poll_interval_sec: 120,
        auto_action: 'none',
        has_secret: true,
        secret_ref_id: 'sec_zhipu_existing',
        secret_updated_at_ms: 1700000123456,
      },
    ]);

    const { renderer, onClose } = await renderModal();

    const sourceSelect = renderer.root.findByProps({ ariaLabel: '查账来源模板' });
    act(() => {
      sourceSelect.props.onChange('zhipu');
    });

    // Secret input reflects existing zhipu secret without requiring re-entry.
    const secretInput = renderer.root.findByProps({ 'data-testid': 'quota-config-secret-input' });
    expect(secretInput.props.placeholder).toContain('已配置');

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    expect(mocks.saveQuotaSecret).not.toHaveBeenCalled();
    expect(mocks.saveQuotaConfig).toHaveBeenCalledTimes(1);
    const sentPayload = mocks.saveQuotaConfig.mock.calls[0][2] as Record<string, unknown>;
    expect(sentPayload).toMatchObject({
      source: 'zhipu',
      previous_source: 'deepseek',
      previous_scope_key: '__global__',
      has_secret: true,
      secret_ref_id: 'sec_zhipu_existing',
      secret_updated_at_ms: 1700000123456,
    });
    expect(onClose).toHaveBeenCalledTimes(1);

    act(() => renderer.unmount());
  });

  it('F09: disabling old primary row in legacy list does not clobber unsaved form draft for a different source', async () => {
    mocks.getQuotaConfigs.mockResolvedValueOnce([
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'deepseek',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 60,
        auto_action: 'cooldown',
      },
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'moonshot',
        scope_key: '__global__',
        enabled: false,
        poll_interval_sec: 120,
        auto_action: 'none',
      },
    ]);

    const { renderer } = await renderModal();

    // User drafts switching dropdown to openrouter (keeping enabled=true, auto_action=cooldown).
    const sourceSelect = renderer.root.findByProps({ ariaLabel: '查账来源模板' });
    act(() => {
      sourceSelect.props.onChange('openrouter');
    });

    // User clicks per-row disable on the old primary deepseek row.
    const disableDeepseekBtn = renderer.root.findByProps({
      'data-testid': 'quota-legacy-disable-btn-deepseek-__global__',
    });
    await act(async () => {
      await disableDeepseekBtn.props.onClick();
    });

    // Unsaved draft for openrouter stays intact.
    expect(renderer.root.findByProps({ ariaLabel: '查账来源模板' }).props.value).toBe('openrouter');
    expect(renderer.root.findByProps({ ariaLabel: '耗尽自动处置' }).props.value).toBe('cooldown');
    expect(renderer.root.findByProps({ type: 'checkbox' }).props.checked).toBe(true);

    act(() => renderer.unmount());
  });
});

describe('ProviderQuotaConfigModal (Wave 3: S07, F15, S08)', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mocks.getQuotaConfigs.mockResolvedValue([]);
    mocks.getQuotaConfig.mockResolvedValue(null);
    mocks.saveQuotaSecret.mockImplementation(
      async (_base: string, _key: string, payload: { secret_ref_id?: string }) => ({
        secret_ref_id: payload.secret_ref_id ?? 'sec_generated',
        has_secret: true,
        secret_updated_at_ms: 1700000000000,
      })
    );
    mocks.saveQuotaConfig.mockImplementation(
      async (_base: string, _key: string, payload: QuotaConfigSavePayload) =>
        ({
          ...payload,
          fence_pending: false,
        }) satisfies QuotaConfigSaveResponse
    );
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('S07: 503 load failure enters load_error, locks form read-only, blocks save, and retry restores server config', async () => {
    const err503 = Object.assign(new Error('HTTP 503 Service Unavailable'), { status: 503 });
    mocks.getQuotaConfigs.mockRejectedValueOnce(err503);

    const { renderer } = await renderModal();

    const body = renderer.root.findByProps({ 'data-load-state': 'load_error' });
    expect(body).toBeTruthy();
    const banner = renderer.root.findByProps({ 'data-testid': 'quota-config-load-error-banner' });
    expect(extractText(banner)).toContain('HTTP 503 Service Unavailable');

    // Form controls and Save button are disabled in load_error state.
    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    expect(saveBtn.props.disabled).toBe(true);
    expect(renderer.root.findByProps({ ariaLabel: '查账来源模板' }).props.disabled).toBe(true);
    expect(renderer.root.findByProps({ ariaLabel: '耗尽自动处置' }).props.disabled).toBe(true);
    expect(renderer.root.findByProps({ type: 'checkbox' }).props.disabled).toBe(true);

    // Even direct invocation of handleSave must be blocked with 0 network writes.
    await act(async () => {
      await saveBtn.props.onClick();
    });
    expect(mocks.saveQuotaSecret).not.toHaveBeenCalled();
    expect(mocks.saveQuotaConfig).not.toHaveBeenCalled();

    // Retry succeeds and restores server configuration + re-enables editing.
    mocks.getQuotaConfigs.mockResolvedValueOnce([
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'deepseek',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 90,
        auto_action: 'cooldown',
      },
    ]);
    const retryBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-retry-load-btn' });
    await act(async () => {
      retryBtn.props.onClick();
      await flushMicrotasks();
    });

    expect(
      renderer.root.findAllByProps({ 'data-testid': 'quota-config-load-error-banner' })
    ).toHaveLength(0);
    expect(renderer.root.findByProps({ 'data-load-state': 'loaded_existing' })).toBeTruthy();
    expect(renderer.root.findByProps({ ariaLabel: '查账来源模板' }).props.value).toBe('deepseek');
    expect(
      renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' }).props.disabled
    ).toBe(false);

    act(() => renderer.unmount());
  });

  it('S07: network timeout enters load_error with zero writes allowed', async () => {
    const timeoutErr = Object.assign(new Error('timeout of 20000ms exceeded'), {
      code: 'ECONNABORTED',
    });
    mocks.getQuotaConfigs.mockRejectedValueOnce(timeoutErr);

    const { renderer } = await renderModal();

    expect(renderer.root.findByProps({ 'data-load-state': 'load_error' })).toBeTruthy();
    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    expect(saveBtn.props.disabled).toBe(true);
    await act(async () => {
      await saveBtn.props.onClick();
    });
    expect(mocks.saveQuotaSecret).not.toHaveBeenCalled();
    expect(mocks.saveQuotaConfig).not.toHaveBeenCalled();

    act(() => renderer.unmount());
  });

  it('S07: confirmed empty config list enters loaded_unconfigured and allows saving defaults', async () => {
    mocks.getQuotaConfigs.mockResolvedValueOnce([]);

    const { renderer, onClose } = await renderModal();

    expect(renderer.root.findByProps({ 'data-load-state': 'loaded_unconfigured' })).toBeTruthy();
    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    expect(saveBtn.props.disabled).toBe(false);

    await act(async () => {
      await saveBtn.props.onClick();
    });

    expect(mocks.saveQuotaConfig).toHaveBeenCalledTimes(1);
    expect(onClose).toHaveBeenCalledTimes(1);

    act(() => renderer.unmount());
  });

  it('F15: clearing account_id and workspace_id strips shadow keys from extra_config while preserving unknown keys', async () => {
    mocks.getQuotaConfigs.mockResolvedValueOnce([
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'newapi-user',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 60,
        auto_action: 'cooldown',
        account_id: 'fixture-id',
        workspace_id: 'ws-old',
        extra_config: {
          account_id: 'fixture-id',
          workspace_id: 'ws-old',
          region_hint: 'ap-east',
        },
      },
    ]);

    const { renderer, onClose } = await renderModal();

    const accountInput = renderer.root.findByProps({ label: 'Account / User ID（可选）' });
    act(() => {
      accountInput.props.onChange({ target: { value: '' } });
    });
    const workspaceInput = renderer.root.findByProps({
      'data-testid': 'quota-config-workspace-id-input',
    });
    act(() => {
      workspaceInput.props.onChange({ target: { value: '' } });
    });

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    expect(mocks.saveQuotaConfig).toHaveBeenCalledTimes(1);
    const sentPayload = mocks.saveQuotaConfig.mock.calls[0][2] as Record<string, unknown>;
    expect(sentPayload.account_id).toBe('');
    expect(sentPayload.workspace_id).toBe('');
    expect(sentPayload.extra_config).toEqual({ region_hint: 'ap-east' });
    expect((sentPayload.extra_config as Record<string, unknown>).account_id).toBeUndefined();
    expect((sentPayload.extra_config as Record<string, unknown>).workspace_id).toBeUndefined();
    expect(onClose).toHaveBeenCalledTimes(1);

    act(() => renderer.unmount());
  });

  it('F15: omits extra_config completely when account_id/workspace_id were the only keys in extra_config', async () => {
    mocks.getQuotaConfigs.mockResolvedValueOnce([
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'newapi-user',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 60,
        auto_action: 'cooldown',
        account_id: 'fixture-id',
        extra_config: {
          account_id: 'fixture-id',
        },
      },
    ]);

    const { renderer } = await renderModal();

    const accountInput = renderer.root.findByProps({ label: 'Account / User ID（可选）' });
    act(() => {
      accountInput.props.onChange({ target: { value: '' } });
    });

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    const sentPayload = mocks.saveQuotaConfig.mock.calls[0][2] as Record<string, unknown>;
    expect(sentPayload.account_id).toBe('');
    expect(sentPayload.extra_config).toBeUndefined();

    act(() => renderer.unmount());
  });

  it('S08: opendesign marks Workspace ID as required and blocks saveQuotaSecret & saveQuotaConfig when blank', async () => {
    mocks.getQuotaConfigs.mockResolvedValueOnce([
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'opendesign',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 60,
        auto_action: 'cooldown',
      },
    ]);

    const { renderer } = await renderModal();

    const workspaceInput = renderer.root.findByProps({
      'data-testid': 'quota-config-workspace-id-input',
    });
    expect(workspaceInput.props.label).toBe('Workspace ID（必填）');
    expect(workspaceInput.props.required).toBe(true);

    const secretInput = renderer.root.findByProps({ 'data-testid': 'quota-config-secret-input' });
    act(() => {
      secretInput.props.onChange({ target: { value: 'fixture-cookie' } });
    });

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    // Zero network writes when validation fails!
    expect(mocks.saveQuotaSecret).not.toHaveBeenCalled();
    expect(mocks.saveQuotaConfig).not.toHaveBeenCalled();
    expect(
      renderer.root.findByProps({ 'data-testid': 'quota-config-workspace-id-input' }).props.error
    ).toContain('Workspace ID');

    // Providing a valid Workspace ID succeeds in one save flow.
    act(() => {
      renderer.root
        .findByProps({ 'data-testid': 'quota-config-workspace-id-input' })
        .props.onChange({ target: { value: 'ws-design-1' } });
    });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    expect(mocks.saveQuotaSecret).toHaveBeenCalledTimes(1);
    expect(mocks.saveQuotaConfig).toHaveBeenCalledTimes(1);
    expect(mocks.saveQuotaConfig.mock.calls[0][2]).toMatchObject({
      source: 'opendesign',
      workspace_id: 'ws-design-1',
    });

    act(() => renderer.unmount());
  });

  it('S08: invalid custom_endpoint or threshold blocks saveQuotaSecret before any network write', async () => {
    mocks.getQuotaConfigs.mockResolvedValueOnce([
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'openrouter-account',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 60,
        auto_action: 'none',
      },
    ]);

    const { renderer } = await renderModal();

    act(() => {
      renderer.root
        .findByProps({ 'data-testid': 'quota-config-custom-endpoint-input' })
        .props.onChange({ target: { value: 'http://insecure.example.com?x=1' } });
      renderer.root
        .findByProps({ 'data-testid': 'quota-config-secret-input' })
        .props.onChange({ target: { value: 'sk-new-secret' } });
    });

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    expect(mocks.saveQuotaSecret).not.toHaveBeenCalled();
    expect(mocks.saveQuotaConfig).not.toHaveBeenCalled();
    expect(
      renderer.root.findByProps({ 'data-testid': 'quota-config-custom-endpoint-input' }).props.error
    ).toContain('HTTPS');

    act(() => renderer.unmount());
  });

  it('S08: updating an existing secret stages under a fresh secret_ref_id so Step 2 failure preserves live config secret_ref_id', async () => {
    mocks.getQuotaConfigs.mockResolvedValueOnce([
      {
        target_kind: 'provider',
        target_id: 'p_openrouter_main',
        source: 'opendesign',
        scope_key: '__global__',
        enabled: true,
        poll_interval_sec: 60,
        auto_action: 'none',
        workspace_id: 'ws-prod-1',
        has_secret: true,
        secret_ref_id: 'sec_live_v1',
        secret_updated_at_ms: 1700000000000,
      },
    ]);
    mocks.saveQuotaConfig.mockRejectedValueOnce(new Error('HTTP 500 config save failed'));

    const { renderer, onClose } = await renderModal();

    act(() => {
      renderer.root
        .findByProps({ 'data-testid': 'quota-config-secret-input' })
        .props.onChange({ target: { value: 'sid=new-secret-v2' } });
    });

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'quota-config-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    // Step 1 wrote to a NEW staged secret_ref_id with staged: true, NEVER overwriting 'sec_live_v1'.
    expect(mocks.saveQuotaSecret).toHaveBeenCalledTimes(1);
    const secretCallPayload = mocks.saveQuotaSecret.mock.calls[0][2] as {
      secret_ref_id?: string;
      staged?: boolean;
      secret: string;
    };
    expect(secretCallPayload.secret).toBe('sid=new-secret-v2');
    expect(secretCallPayload.staged).toBe(true);
    expect(secretCallPayload.secret_ref_id).toBeTruthy();
    expect(secretCallPayload.secret_ref_id).not.toBe('sec_live_v1');

    // Step 2 attempted to switch config to that staged ref and failed; modal stays open with error.
    expect(mocks.saveQuotaConfig).toHaveBeenCalledTimes(1);
    expect(mocks.saveQuotaConfig.mock.calls[0][2]).toMatchObject({
      secret_ref_id: secretCallPayload.secret_ref_id,
    });
    expect(onClose).not.toHaveBeenCalled();
    expect(
      extractText(renderer.root.findByProps({ 'data-testid': 'quota-config-error-banner' }))
    ).toContain('HTTP 500 config save failed');

    act(() => renderer.unmount());
  });
});
