import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type {
  CodexCoverageWindowRecord,
  CodexProbeBudgetPreviewResponse,
  CodexProbePolicyConfig,
  CodexProbeRunRecord,
  CodexResponseObservationRecord,
  CodexTargetDegradationSummary,
} from '@/types';
import { CodexDegradationConsole } from './CodexDegradationConsole';
import { CodexMonitoringWorkspaceCard } from './CodexMonitoringWorkspaceCard';

const mocks = vi.hoisted(() => ({
  getCodexProbePolicy: vi.fn(),
  saveCodexProbePolicy: vi.fn(),
  listCodexTargetDegradations: vi.fn(),
  listCodexProbeRuns: vi.fn(),
  getCodexProbeRun: vi.fn(),
  listCodexObservations: vi.fn(),
  listCodexCoverageWindows: vi.fn(),
  previewCodexProbeBudget: vi.fn(),
  runCodexSingleProbe: vi.fn(),
  runCodexBatchProbe: vi.fn(),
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
    getCodexProbePolicy: mocks.getCodexProbePolicy,
    saveCodexProbePolicy: mocks.saveCodexProbePolicy,
    listCodexTargetDegradations: mocks.listCodexTargetDegradations,
    listCodexProbeRuns: mocks.listCodexProbeRuns,
    getCodexProbeRun: mocks.getCodexProbeRun,
    listCodexObservations: mocks.listCodexObservations,
    listCodexCoverageWindows: mocks.listCodexCoverageWindows,
    previewCodexProbeBudget: mocks.previewCodexProbeBudget,
    runCodexSingleProbe: mocks.runCodexSingleProbe,
    runCodexBatchProbe: mocks.runCodexBatchProbe,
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

const samplePolicy: CodexProbePolicyConfig = {
  action: 'deprioritize',
  auto_recheck_on_passive: true,
  scheduled_enabled: false,
  scheduled_interval_min: 180,
  hourly_budget_per_target: 1,
  default_model: 'gpt-6.3-astra',
  audio_capable_models: ['gpt-6.3-astra'],
  lease_duration_sec: 600,
};

const sampleTargets: CodexTargetDegradationSummary[] = [
  {
    target_kind: 'auth',
    target_id: 'codex-auth-1',
    display_name: 'plus-1@example.com',
    model: 'gpt-6.3-astra',
    badge: 'confirmed_degraded',
    badge_reason: 'top_p=0.98 + audio_degraded',
    passive_anomaly_count: 3,
    active_anomaly_count_3h: 2,
    latest_top_p: 0.98,
    latest_audio_status: 'audio_degraded',
    service_tier: 'flex',
    cf_ray_pop: 'NRT',
    active_action: 'suppressed_no_alternative',
    suppressed_reason: 'coding-primary 组无其余健康节点',
    latest_run_id: 'run-1',
  },
  {
    target_kind: 'provider',
    target_id: 'p_relay_openai',
    display_name: 'Relay OpenAI',
    model: 'gpt-6.3-astra',
    badge: 'normal',
    passive_anomaly_count: 0,
    active_anomaly_count_3h: 0,
    latest_top_p: 1.0,
    latest_audio_status: 'ok',
    service_tier: 'priority',
    cf_ray_pop: 'SJC',
    latest_run_id: 'run-2',
  },
];

const sampleRun: CodexProbeRunRecord = {
  run_id: 'run-1',
  target_kind: 'auth',
  target_id: 'codex-auth-1',
  display_name: 'plus-1@example.com',
  model: 'gpt-6.3-astra',
  trigger_source: 'manual',
  status: 'completed',
  verdict: 'confirmed_degraded',
  text_step_status: 'completed',
  text_top_p: 0.98,
  text_top_p_ok: false,
  text_latency_ms: 320,
  text_input_tokens: 18,
  text_output_tokens: 3,
  audio_capable: true,
  audio_step_status: 'audio_degraded',
  audio_reply: 'SILENCE',
  audio_http_status: 200,
  audio_latency_ms: 480,
  audio_input_tokens: 60,
  audio_output_tokens: 7,
  response_model: 'gpt-6.3-astra',
  service_tier: 'flex',
  safety_buffering_enabled: true,
  safety_buffering_faster_model: 'gpt-6.3-fast',
  cf_ray: '99112233-NRT',
  cf_ray_pop: 'NRT',
  action_taken: 'suppressed_no_alternative',
  suppressed_reason: 'coding-primary 组无其余健康节点',
  started_at_ms: 1_760_000_000_000,
  finished_at_ms: 1_760_000_000_900,
  updated_at_ms: 1_760_000_000_900,
};

const sampleObservations: CodexResponseObservationRecord[] = [
  {
    attempt_id: 'att-1',
    traffic_kind: 'business',
    target_kind: 'auth',
    target_id: 'codex-auth-1',
    model: 'gpt-6.3-astra',
    response_model: 'gpt-6.3-astra',
    schema_version: 1,
    request_top_p: null,
    request_top_p_source: 'default',
    response_top_p: 0.98,
    top_p_comparable: true,
    top_p_anomalous: true,
    service_tier: 'flex',
    safety_buffering_enabled: true,
    safety_buffering_faster_model: 'gpt-6.3-fast',
    cf_ray_pop: 'NRT',
    http_status: 200,
    observed_at_ms: 1_760_000_000_000,
  },
];

const sampleCoverage: CodexCoverageWindowRecord[] = [
  {
    boot_id: 'boot-abc',
    window_start_ms: 1_760_000_000_000,
    window_end_ms: 1_760_000_600_000,
    first_seq: 1,
    last_seq: 42,
    expected_count: 42,
    observed_count: 42,
    complete: true,
    updated_at_ms: 1_760_000_605_000,
  },
];

const sampleProbePreview: CodexProbeBudgetPreviewResponse = {
  preview_id: 'probe-prev-555',
  eligible_count: 2,
  blocked_count: 0,
  total_estimated_steps: 4,
  total_estimated_tokens: 176,
  targets: [
    {
      target_kind: 'auth',
      target_id: 'codex-auth-1',
      model: 'gpt-6.3-astra',
      audio_capable: true,
      hourly_used: 0,
      hourly_limit: 1,
      can_run: true,
      estimated_steps: 2,
      estimated_tokens: 88,
    },
  ],
};

describe('CodexDegradationConsole & CodexMonitoringWorkspaceCard', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mocks.getCodexProbePolicy.mockResolvedValue({ status: 'ok', policy: samplePolicy });
    mocks.saveCodexProbePolicy.mockImplementation(async (_b, _k, policy) => ({
      status: 'ok',
      policy,
    }));
    mocks.listCodexTargetDegradations.mockResolvedValue({ status: 'ok', items: sampleTargets });
    mocks.listCodexProbeRuns.mockResolvedValue({ status: 'ok', items: [sampleRun] });
    mocks.getCodexProbeRun.mockResolvedValue({ status: 'ok', item: sampleRun });
    mocks.listCodexObservations.mockResolvedValue({ status: 'ok', items: sampleObservations });
    mocks.listCodexCoverageWindows.mockResolvedValue({ status: 'ok', items: sampleCoverage });
    mocks.previewCodexProbeBudget.mockResolvedValue(sampleProbePreview);
    mocks.runCodexSingleProbe.mockResolvedValue({ status: 'ok', item: sampleRun });
    mocks.runCodexBatchProbe.mockResolvedValue({ status: 'ok', items: [sampleRun] });
  });

  it('hides both console and monitoring workspace card in Panel Lite with zero API calls', () => {
    let r1!: ReactTestRenderer;
    let r2!: ReactTestRenderer;
    act(() => {
      r1 = create(
        <CodexDegradationConsole managerServiceAvailable={false} managerServiceBase="" />
      );
      r2 = create(
        <CodexMonitoringWorkspaceCard managerServiceAvailable={false} managerServiceBase="" />
      );
    });
    expect(r1.toJSON()).toBeNull();
    expect(r2.toJSON()).toBeNull();
    expect(mocks.getCodexProbePolicy).not.toHaveBeenCalled();
    expect(mocks.listCodexTargetDegradations).not.toHaveBeenCalled();
    act(() => {
      r1.unmount();
      r2.unmount();
    });
  });

  it('renders Trial Hold empty state gracefully without crashing', async () => {
    mocks.getCodexProbePolicy.mockResolvedValueOnce({
      status: 'trial_hold_uninitialized',
      policy: samplePolicy,
    });
    mocks.listCodexTargetDegradations.mockResolvedValueOnce({
      status: 'trial_hold_uninitialized',
      items: [],
    });
    mocks.listCodexProbeRuns.mockResolvedValueOnce({
      status: 'trial_hold_uninitialized',
      items: [],
    });
    mocks.listCodexObservations.mockResolvedValueOnce({
      status: 'trial_hold_uninitialized',
      items: [],
    });
    mocks.listCodexCoverageWindows.mockResolvedValueOnce({
      status: 'trial_hold_uninitialized',
      items: [],
    });

    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexDegradationConsole
          managerServiceAvailable
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
        />
      );
    });
    await flush();

    const banner = renderer.root.findByProps({ 'data-testid': 'trial-hold-banner' });
    expect(extractText(banner)).toContain('trial_hold_uninitialized');
    expect(
      renderer.root.findByProps({ 'data-testid': 'save-probe-policy-btn' }).props.disabled
    ).toBe(true);
    act(() => renderer.unmount());
  });

  it('saves probe policy, runs batch probe with budget preview_id, opens dual-probe report, and displays observations & coverage tabs', async () => {
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexDegradationConsole
          managerServiceAvailable
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
        />
      );
    });
    await flush();

    const root = renderer.root;

    // Target table displays suppressed_no_alternative badge
    const targetsTable = root.findByProps({ 'data-testid': 'degradation-targets-table' });
    expect(extractText(targetsTable)).toContain('已抑制：无可用替代路径');

    // Save probe policy
    await act(async () => {
      await root.findByProps({ 'data-testid': 'save-probe-policy-btn' }).props.onClick();
    });
    expect(mocks.saveCodexProbePolicy).toHaveBeenCalledWith(
      'http://127.0.0.1:18317/api/v2/cpamp',
      'admin-key',
      expect.objectContaining({
        action: 'deprioritize',
        hourly_budget_per_target: 1,
        audio_capable_models: ['gpt-6.3-astra'],
      })
    );

    // Batch probe with budget preview confirmation (must omit audio_capable so backend catalog/input_modalities stay authoritative)
    await act(async () => {
      await root.findByProps({ 'data-testid': 'batch-probe-trigger-btn' }).props.onClick();
    });
    expect(mocks.previewCodexProbeBudget).toHaveBeenCalledTimes(1);
    const previewTargets = mocks.previewCodexProbeBudget.mock.calls[0][2] as Array<
      Record<string, unknown>
    >;
    expect(previewTargets).toHaveLength(2);
    for (const targetSpec of previewTargets) {
      expect(targetSpec.audio_capable).toBeUndefined();
      expect('audio_capable' in targetSpec).toBe(false);
    }
    await act(async () => {
      await root.findByProps({ 'data-testid': 'budget-preview-confirm-btn' }).props.onClick();
    });
    expect(mocks.runCodexBatchProbe).toHaveBeenCalledWith(
      'http://127.0.0.1:18317/api/v2/cpamp',
      'admin-key',
      expect.objectContaining({ preview_id: 'probe-prev-555' })
    );
    const batchPayload = mocks.runCodexBatchProbe.mock.calls[0][2] as {
      targets: Array<Record<string, unknown>>;
    };
    for (const targetSpec of batchPayload.targets) {
      expect(targetSpec.audio_capable).toBeUndefined();
    }

    // Single probe button also omits audio_capable
    await act(async () => {
      await root.findByProps({ 'data-testid': 'single-probe-btn-codex-auth-1' }).props.onClick();
    });
    const singlePreviewTargets = mocks.previewCodexProbeBudget.mock.calls[1][2] as Array<
      Record<string, unknown>
    >;
    expect(singlePreviewTargets).toHaveLength(1);
    expect(singlePreviewTargets[0].audio_capable).toBeUndefined();
    expect('audio_capable' in singlePreviewTargets[0]).toBe(false);

    // Switch to Runs tab and open full dual-probe report modal
    act(() => {
      root.findByProps({ 'data-testid': 'probe-tab-runs' }).props.onClick();
    });
    act(() => {
      root.findByProps({ 'data-testid': 'open-run-report-run-1' }).props.onClick();
    });
    const reportModal = root.findByProps({ 'data-testid': 'codex-probe-report-modal' });
    expect(extractText(reportModal)).toContain('99112233-NRT');
    expect(extractText(reportModal)).toContain('gpt-6.3-fast');

    // Switch to Passive Observations tab
    act(() => {
      root.findByProps({ 'data-testid': 'probe-tab-observations' }).props.onClick();
    });
    const obsTable = root.findByProps({ 'data-testid': 'passive-observations-table' });
    expect(extractText(obsTable)).toContain('0.98');
    expect(extractText(obsTable)).toContain('异常');

    // Switch to Coverage Windows tab
    act(() => {
      root.findByProps({ 'data-testid': 'probe-tab-coverage' }).props.onClick();
    });
    const covTable = root.findByProps({ 'data-testid': 'coverage-windows-table' });
    expect(extractText(covTable).replace(/\s+/g, ' ')).toContain('42 / 42');
    expect(extractText(covTable)).toContain('完整');

    act(() => renderer.unmount());
  });
});
