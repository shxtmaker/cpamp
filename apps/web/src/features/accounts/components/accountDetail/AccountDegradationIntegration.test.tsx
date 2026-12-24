import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { describe, expect, it, vi } from 'vitest';
import type { CodexTargetDegradationSummary } from '@/types';
import { AccountOverviewTab } from './AccountOverviewTab';
import { AccountDiagnosticsTab } from './AccountDiagnosticsTab';
import type { AccountDetailViewModel } from '@/features/accounts/model/accountDetailViewModel';
import type { AccountRow } from '@/features/accounts/model/accountRows';

vi.mock('react-i18next', () => ({
  initReactI18next: { type: '3rdParty', init: () => undefined },
  useTranslation: () => ({
    t: (key: string, options?: { defaultValue?: string }) => options?.defaultValue ?? key,
    i18n: { language: 'zh-CN' },
  }),
}));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const extractText = (node: ReactTestInstance): string =>
  node.children
    .map((child) =>
      typeof child === 'string' || typeof child === 'number' ? String(child) : extractText(child)
    )
    .join(' ');

const mockDetailView = {
  health: {
    status: 'available',
    labelKey: 'accounts.health_available',
    tooltipKey: 'accounts.health_available',
    tooltipParams: {},
    resetAtMs: null,
  },
  quota: {
    cooldown: null,
  },
  overview: {
    decision: {
      status: 'available',
      labelKey: 'accounts.health_available',
      reasonKey: 'accounts.reason_ready',
      reasonParams: {},
      basisLabelKey: 'accounts.basis_live',
      observedAtMs: null,
    },
    capacity: {
      kind: 'single_remaining',
      statusLabelKey: 'accounts.capacity_ok',
      remainingPercent: 80,
      descriptionKey: 'accounts.capacity_desc',
      fields: [],
    },
    credential: {
      sourceLabelKey: 'accounts.cred_file',
      statusLabelKey: 'accounts.cred_valid',
      fields: [],
    },
    recentStatus: {
      recentRequests: [],
      statusMessage: '',
    },
    activity: {
      scope: 'monitoring_7d',
      scopeDays: 7,
      hasActivity: false,
      emptyStateKey: 'accounts.empty',
      sourceLabelKey: 'accounts.source',
      metrics: [],
    },
    attention: null,
  },
  strategy: {
    conclusion: {
      evidenceStatus: 'current',
      evidenceStatusLabelKey: 'accounts.evidence_current',
      priority: null,
      actionLabelKey: 'accounts.action_keep',
      reasonKey: 'accounts.reason_ready',
      sourceLabelKey: 'accounts.source',
      observedAtMs: null,
      latestActivityAtMs: null,
    },
    activity: {
      totalCalls: 0,
      failureRate: 0,
      p95LatencyMs: null,
      recentFailure: null,
    },
    inspectionFields: [],
    codexBadges: [],
    actionCandidates: [],
  },
} as unknown as AccountDetailViewModel;

const mockCodexRow = {
  key: 'codex-1',
  selectionKey: 'codex-1',
  fileName: 'codex-plus.json',
  accountLabel: 'plus@example.com',
  provider: 'codex',
  authIndex: 'auth-codex-1',
} as unknown as AccountRow;

const mockSummary: CodexTargetDegradationSummary = {
  target_kind: 'auth',
  target_id: 'auth-codex-1',
  display_name: 'plus@example.com',
  model: 'gpt-6.3-astra',
  badge: 'suspected',
  badge_reason: '被动流检出 top_p=0.98',
  passive_anomaly_count: 1,
  active_anomaly_count_3h: 0,
  latest_top_p: 0.98,
  latest_audio_status: 'ok',
  service_tier: 'priority',
  cf_ray_pop: 'SIN',
  latest_run_id: 'run-acct-9',
};

describe('Account detail Codex degradation wiring', () => {
  it('renders degradation card with probe & report buttons in AccountOverviewTab for Codex accounts and hides in Panel Lite', () => {
    const onProbe = vi.fn();
    const onReport = vi.fn();
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <AccountOverviewTab
          detailView={mockDetailView}
          getHealthStatusClass={() => 'ok'}
          onSelectTab={vi.fn()}
          managerServiceAvailable
          isCodexAccount
          codexDegradationSummary={mockSummary}
          onProbeCodexDegradation={onProbe}
          onOpenCodexDegradationReport={onReport}
        />
      );
    });

    const card = renderer.root.findByProps({ 'data-testid': 'codex-degradation-status-card' });
    expect(extractText(card)).toContain('疑似降智');
    act(() => {
      renderer.root.findByProps({ 'data-testid': 'degradation-card-probe-btn' }).props.onClick();
      renderer.root.findByProps({ 'data-testid': 'degradation-card-report-btn' }).props.onClick();
    });
    expect(onProbe).toHaveBeenCalledTimes(1);
    expect(onReport).toHaveBeenCalledTimes(1);
    act(() => renderer.unmount());

    // Panel Lite hides the card
    let liteRenderer!: ReactTestRenderer;
    act(() => {
      liteRenderer = create(
        <AccountOverviewTab
          detailView={mockDetailView}
          getHealthStatusClass={() => 'ok'}
          onSelectTab={vi.fn()}
          managerServiceAvailable={false}
          isCodexAccount
          codexDegradationSummary={mockSummary}
        />
      );
    });
    expect(
      liteRenderer.root.findAllByProps({ 'data-testid': 'codex-degradation-status-card' })
    ).toHaveLength(0);
    act(() => liteRenderer.unmount());
  });

  it('renders degradation card in AccountDiagnosticsTab with Trial Hold graceful banner', () => {
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <AccountDiagnosticsTab
          row={mockCodexRow}
          detailView={mockDetailView}
          inspectionLoading={false}
          candidatesLoading={false}
          candidatesError=""
          events={[]}
          eventsTotalCount={0}
          eventsHasMore={false}
          eventsLoading={false}
          eventsRefreshing={false}
          eventsAppending={false}
          eventsError=""
          eventsUnavailable={false}
          nextBeforeMs={null}
          nextBeforeId={null}
          onRefreshEvents={vi.fn()}
          onLoadMoreEvents={vi.fn()}
          managerServiceAvailable
          codexDegradationTrialHold
        />
      );
    });
    const banner = renderer.root.findByProps({ 'data-testid': 'trial-hold-banner' });
    expect(extractText(banner)).toContain('trial_hold_uninitialized');
    act(() => renderer.unmount());
  });
});
