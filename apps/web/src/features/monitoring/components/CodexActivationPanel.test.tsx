import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  CodexAccountPolicy,
  CodexActivationLog,
  CodexActivationSchedulePreviewResponse,
  CodexActivationSettings,
} from '@/types';
import { CodexActivationPanel } from './CodexActivationPanel';

const mocks = vi.hoisted(() => ({
  getCodexActivationSettings: vi.fn(),
  saveCodexActivationSettings: vi.fn(),
  previewCodexActivationSchedule: vi.fn(),
  listCodexAccountPolicies: vi.fn(),
  saveCodexAccountPolicy: vi.fn(),
  listCodexActivationLogs: vi.fn(),
  triggerCodexActivation: vi.fn(),
  showNotification: vi.fn(),
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: { defaultValue?: string }) => options?.defaultValue ?? key,
    i18n: { language: 'zh-CN' },
  }),
}));

vi.mock('@/services/api/extensions', () => ({
  extensionsApi: {
    getCodexActivationSettings: mocks.getCodexActivationSettings,
    saveCodexActivationSettings: mocks.saveCodexActivationSettings,
    previewCodexActivationSchedule: mocks.previewCodexActivationSchedule,
    listCodexAccountPolicies: mocks.listCodexAccountPolicies,
    saveCodexAccountPolicy: mocks.saveCodexAccountPolicy,
    listCodexActivationLogs: mocks.listCodexActivationLogs,
    triggerCodexActivation: mocks.triggerCodexActivation,
  },
}));

vi.mock('@/stores', () => ({
  useAuthStore: (selector: (state: { managementKey: string }) => unknown) =>
    selector({ managementKey: 'admin-key' }),
  useNotificationStore: (
    selector?: (state: { showNotification: typeof mocks.showNotification }) => unknown
  ) => {
    const state = { showNotification: mocks.showNotification };
    return selector ? selector(state) : state;
  },
}));

vi.mock('@/components/ui/Modal', () => ({
  Modal: ({
    open,
    title,
    children,
    footer,
  }: {
    open: boolean;
    title?: React.ReactNode;
    children?: React.ReactNode;
    footer?: React.ReactNode;
  }) => (open ? <div data-testid="mock-modal">{title}{children}{footer}</div> : null),
}));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const flush = async () => {
  await act(async () => {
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

const sampleSettings: CodexActivationSettings = {
  emergency_stop: false,
  enabled: false,
  allowed_plan_types: ['plus'],
  default_schedule_mode: 'time_points',
  default_schedule_config: {
    timezone: 'Asia/Shanghai',
    time_points: ['06:30', '11:35'],
    weekdays_only: false,
    interval_minutes: 305,
    anchor_time: '06:30',
    cron_expression: '30 6,11 * * 1-5',
    post_reset_delay_sec: 30,
  },
  default_daily_budget: 2,
  weekly_usage_ceiling_percent: 95,
  quiet_hours: {
    enabled: true,
    start: '23:00',
    end: '06:00',
    timezone: 'Asia/Shanghai',
  },
  model: 'gpt-6.3-astra',
  reasoning_effort: 'low',
  post_reset_delay_sec: 30,
};

const samplePolicies: CodexAccountPolicy[] = [
  {
    account_id: 'acct-plus-1',
    display_name: 'alice-plus@example.com',
    plan_type: 'plus',
    mode: 'inherit',
    last_window_state: 'unactivated_ready',
    last_confirmed_reset_at_ms: 1_760_000_000_000,
    last_checked_at_ms: 1_759_999_000_000,
  },
  {
    account_id: 'acct-plus-2',
    display_name: 'bob-plus@example.com',
    plan_type: 'plus',
    mode: 'disabled',
    last_window_state: 'active_in_progress',
    last_confirmed_reset_at_ms: 1_760_010_000_000,
  },
];

const sampleLogs: CodexActivationLog[] = [
  {
    log_id: 'log-1',
    billing_domain: 'codex',
    account_id: 'acct-plus-1',
    window_scope: '5h',
    trigger_source: 'schedule',
    schedule_mode: 'time_points',
    window_state: 'active_confirmed_zero',
    status: 'skipped',
    skip_reason: 'confirmed_reset_anchor_still_active',
    input_tokens: 0,
    output_tokens: 0,
    latency_ms: 120,
    created_at_ms: 1_760_000_000_000,
    updated_at_ms: 1_760_000_000_000,
  },
  {
    log_id: 'log-2',
    billing_domain: 'codex',
    account_id: 'acct-plus-1',
    window_scope: '5h',
    trigger_source: 'manual',
    schedule_mode: 'reset_follow',
    window_state: 'unactivated_ready',
    status: 'uncertain',
    skip_reason: 'upstream_timeout_reconcile_required',
    input_tokens: 18,
    output_tokens: 3,
    latency_ms: 5200,
    created_at_ms: 1_760_000_500_000,
    updated_at_ms: 1_760_000_500_000,
  },
];

const samplePreview: CodexActivationSchedulePreviewResponse = {
  preview_id: 'act-prev-777',
  valid: true,
  errors: [],
  warnings: [],
  next_fire_times_ms: [1, 2, 3, 4, 5],
  next_fire_times_iso: [
    '2026-12-25T06:30:00+08:00',
    '2026-12-25T11:30:00+08:00',
    '2026-12-28T06:30:00+08:00',
    '2026-12-28T11:30:00+08:00',
    '2026-12-29T06:30:00+08:00',
  ],
  eligible_accounts: 2,
  estimated_daily_calls: 4,
  estimated_daily_tokens: 84,
};

describe('CodexActivationPanel', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mocks.getCodexActivationSettings.mockResolvedValue({
      status: 'ok',
      settings: sampleSettings,
    });
    mocks.listCodexAccountPolicies.mockResolvedValue({
      status: 'ok',
      items: samplePolicies,
    });
    mocks.listCodexActivationLogs.mockResolvedValue({
      status: 'ok',
      items: sampleLogs,
    });
    mocks.previewCodexActivationSchedule.mockResolvedValue(samplePreview);
    mocks.saveCodexActivationSettings.mockImplementation(async (_b, _k, settings) => ({
      status: 'ok',
      settings,
    }));
    mocks.saveCodexAccountPolicy.mockImplementation(async (_b, _k, _id, policy) => ({
      status: 'ok',
      item: policy,
    }));
    mocks.triggerCodexActivation.mockResolvedValue({
      status: 'ok',
      results: sampleLogs,
    });
  });

  it('returns null and makes zero API calls in Panel Lite mode (managerServiceAvailable=false)', () => {
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexActivationPanel managerServiceAvailable={false} managerServiceBase="" />
      );
    });
    expect(renderer.toJSON()).toBeNull();
    expect(mocks.getCodexActivationSettings).not.toHaveBeenCalled();
    expect(mocks.listCodexAccountPolicies).not.toHaveBeenCalled();
    expect(mocks.listCodexActivationLogs).not.toHaveBeenCalled();
    act(() => renderer.unmount());
  });

  it('gracefully renders Trial Hold empty state banner without crashing', async () => {
    mocks.getCodexActivationSettings.mockResolvedValueOnce({
      status: 'trial_hold_uninitialized',
      settings: sampleSettings,
    });
    mocks.listCodexAccountPolicies.mockResolvedValueOnce({
      status: 'trial_hold_uninitialized',
      items: [],
    });
    mocks.listCodexActivationLogs.mockResolvedValueOnce({
      status: 'trial_hold_uninitialized',
      items: [],
    });

    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexActivationPanel
          managerServiceAvailable
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
        />
      );
    });
    await flush();

    const banner = renderer.root.findByProps({ 'data-testid': 'trial-hold-banner' });
    expect(extractText(banner)).toContain('trial_hold_uninitialized');
    expect(
      renderer.root.findByProps({ 'data-testid': 'save-activation-settings-btn' }).props.disabled
    ).toBe(true);
    act(() => renderer.unmount());
  });

  it('switches across all 4 schedule modes, runs live cron preview for next 5 fire times, and shows reset_follow quiet-hours deferral notice', async () => {
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexActivationPanel
          managerServiceAvailable
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
        />
      );
    });
    await flush();

    const root = renderer.root;
    // Default time_points panel
    expect(root.findByProps({ 'data-testid': 'schedule-panel-time_points' })).toBeDefined();

    // Switch to interval
    act(() => {
      root.findByProps({ 'data-testid': 'schedule-mode-tab-interval' }).props.onClick();
    });
    expect(root.findByProps({ 'data-testid': 'schedule-panel-interval' })).toBeDefined();

    // Switch to cron and trigger live preview of next 5 fire times
    act(() => {
      root.findByProps({ 'data-testid': 'schedule-mode-tab-cron' }).props.onClick();
    });
    expect(root.findByProps({ 'data-testid': 'schedule-panel-cron' })).toBeDefined();

    await act(async () => {
      await root.findByProps({ 'data-testid': 'cron-preview-btn' }).props.onClick();
    });
    expect(mocks.previewCodexActivationSchedule).toHaveBeenCalledTimes(1);
    const fireTimes = root.findByProps({ 'data-testid': 'cron-next-fire-times' });
    expect(fireTimes.findAllByType('li')).toHaveLength(5);

    // Show server validation errors when preview returns invalid
    mocks.previewCodexActivationSchedule.mockResolvedValueOnce({
      ...samplePreview,
      valid: false,
      errors: ['Cron 间隔小于最小允许值'],
      next_fire_times_iso: [],
    });
    await act(async () => {
      await root.findByProps({ 'data-testid': 'cron-preview-btn' }).props.onClick();
    });
    expect(extractText(root.findByProps({ 'data-testid': 'cron-preview-errors' }))).toContain(
      'Cron 间隔小于最小允许值'
    );

    // Switch to reset_follow and verify quiet-hours deferral notice
    act(() => {
      root.findByProps({ 'data-testid': 'schedule-mode-tab-reset_follow' }).props.onClick();
    });
    const deferralNotice = root.findByProps({ 'data-testid': 'quiet-hours-deferral-notice' });
    expect(extractText(deferralNotice)).toContain('23:00');
    expect(extractText(deferralNotice)).toContain('06:00');
    act(() => renderer.unmount());
  });

  it('triggers budget preview modal and sends preview_id on manual activation without asking Admin Key', async () => {
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexActivationPanel
          managerServiceAvailable
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
        />
      );
    });
    await flush();

    const root = renderer.root;
    await act(async () => {
      await root.findByProps({ 'data-testid': 'manual-trigger-activation-btn' }).props.onClick();
    });
    expect(mocks.previewCodexActivationSchedule).toHaveBeenCalledTimes(1);
    expect(root.findByProps({ 'data-testid': 'codex-budget-preview-modal' })).toBeDefined();

    await act(async () => {
      await root.findByProps({ 'data-testid': 'budget-preview-confirm-btn' }).props.onClick();
    });
    expect(mocks.triggerCodexActivation).toHaveBeenCalledWith(
      'http://127.0.0.1:18317/api/v2/cpamp',
      'admin-key',
      expect.objectContaining({ preview_id: 'act-prev-777' })
    );
    act(() => renderer.unmount());
  });

  it('supports per-account override save, emergency kill switch, skip reason log inspection, and Reconcile Uncertain', async () => {
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexActivationPanel
          managerServiceAvailable
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
        />
      );
    });
    await flush();

    const root = renderer.root;

    // Emergency Kill Switch toggle
    await act(async () => {
      await root.findByProps({ 'data-testid': 'emergency-stop-toggle-btn' }).props.onClick();
    });
    expect(mocks.saveCodexActivationSettings).toHaveBeenCalledWith(
      'http://127.0.0.1:18317/api/v2/cpamp',
      'admin-key',
      expect.objectContaining({ emergency_stop: true })
    );

    // Per-account policy table displays window state & custom editor saves via saveCodexAccountPolicy
    const policyTable = root.findByProps({ 'data-testid': 'account-policies-table' });
    expect(extractText(policyTable)).toContain('unactivated_ready');
    expect(extractText(policyTable)).toContain('alice-plus@example.com');

    act(() => {
      root.findByProps({ 'data-testid': 'edit-policy-acct-plus-1' }).props.onClick();
    });
    expect(root.findByProps({ 'data-testid': 'account-policy-modal' })).toBeDefined();
    await act(async () => {
      await root.findByProps({ 'data-testid': 'save-account-policy-modal-btn' }).props.onClick();
    });
    expect(mocks.saveCodexAccountPolicy).toHaveBeenCalledWith(
      'http://127.0.0.1:18317/api/v2/cpamp',
      'admin-key',
      'acct-plus-1',
      expect.objectContaining({ account_id: 'acct-plus-1' })
    );

    // Activation & skip logs viewer displays skip_reason, window_state, tokens, latency, and Reconcile Uncertain
    const logsTable = root.findByProps({ 'data-testid': 'activation-logs-table' });
    const logsText = extractText(logsTable);
    expect(logsText).toContain('active_confirmed_zero');
    expect(logsText).toContain('confirmed_reset_anchor_still_active');
    expect(logsText).toContain('18 / 3');
    expect(logsText).toContain('5200 ms');

    await act(async () => {
      await root.findByProps({ 'data-testid': 'reconcile-row-log-2' }).props.onClick();
    });
    expect(mocks.triggerCodexActivation).toHaveBeenCalledWith(
      'http://127.0.0.1:18317/api/v2/cpamp',
      'admin-key',
      { account_ids: ['acct-plus-1'], reconcile_only: true }
    );
    act(() => renderer.unmount());
  });
});
