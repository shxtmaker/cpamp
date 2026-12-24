import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { describe, expect, it, vi } from 'vitest';
import type { CodexTargetDegradationSummary } from '@/types';
import { buildProviderRows } from '@/components/providers/ProviderTable/rowData';
import { ProviderTable } from '@/components/providers/ProviderTable/ProviderTable';
import { ProviderCardGrid } from '@/components/providers/ProviderTable/ProviderCardGrid';
import { ProviderOverviewTab } from '@/components/providers/ProviderWorkspaceDrawer/ProviderOverviewTab';
import type { ProviderDrawerFormState } from '@/components/providers/ProviderWorkspaceDrawer/useProviderDrawerEditor';
import type { ProviderRecentUsageMap } from '@/components/providers/utils';

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: { defaultValue?: string }) => options?.defaultValue ?? key,
    i18n: { language: 'zh-CN' },
  }),
}));

vi.mock('@/stores', () => ({
  useNotificationStore: (selector?: (state: { showNotification: ReturnType<typeof vi.fn> }) => unknown) => {
    const state = { showNotification: vi.fn() };
    return selector ? selector(state) : state;
  },
}));

vi.mock('@/components/providers/ProviderQuotaOverviewCard', () => ({
  ProviderQuotaOverviewCard: () => <div data-testid="mock-quota-card" />,
}));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const extractText = (node: ReactTestInstance): string =>
  node.children
    .map((child) =>
      typeof child === 'string' || typeof child === 'number' ? String(child) : extractText(child)
    )
    .join(' ');

const sampleRows = buildProviderRows({
  gemini: [],
  codex: [
    {
      id: 'p_codex_1',
      name: 'Codex Upstream',
      apiKey: 'sk-codex-1',
      baseUrl: 'https://api.openai.com/v1',
    },
  ],
  claude: [
    {
      id: 'p_claude_1',
      name: 'Claude Upstream',
      apiKey: 'sk-claude-1',
      baseUrl: 'https://api.anthropic.com',
    },
  ],
  vertex: [],
  openai: [
    {
      id: 'p_openai_1',
      name: 'OpenAI Relay',
      baseUrl: 'https://relay.example.com/v1',
      apiKeyEntries: [{ apiKey: 'sk-relay-1' }],
    },
  ],
  usageByProvider: new Map() as ProviderRecentUsageMap,
});

const degradedSummary: CodexTargetDegradationSummary = {
  target_kind: 'provider',
  target_id: 'p_openai_1',
  display_name: 'OpenAI Relay',
  model: 'gpt-6.3-astra',
  badge: 'confirmed_degraded',
  badge_reason: 'top_p=0.98 + audio_degraded',
  passive_anomaly_count: 2,
  active_anomaly_count_3h: 2,
  latest_top_p: 0.98,
  latest_audio_status: 'audio_degraded',
  service_tier: 'flex',
  cf_ray_pop: 'NRT',
  active_action: 'suppressed_no_alternative',
  suppressed_reason: '无其余健康节点',
  latest_run_id: 'run-provider-1',
};

describe('Provider degradation badge & report wiring', () => {
  it('renders degradation badges in ProviderTable and ProviderCardGrid only for OpenAI/Codex providers and opens report on click', () => {
    const openaiRow = sampleRows.find((r) => r.kind === 'openai')!;
    const claudeRow = sampleRows.find((r) => r.kind === 'claude')!;
    const degradationsByRowKey = new Map<string, CodexTargetDegradationSummary>([
      [openaiRow.key, degradedSummary],
      [claudeRow.key, { ...degradedSummary, target_id: 'p_claude_1' }],
    ]);

    const onOpenReport = vi.fn();
    const onProbe = vi.fn();

    let tableRenderer!: ReactTestRenderer;
    act(() => {
      tableRenderer = create(
        <ProviderTable
          rows={sampleRows}
          resolvedTheme="light"
          onEdit={vi.fn()}
          onDelete={vi.fn()}
          degradationsByRowKey={degradationsByRowKey}
          onOpenDegradationReport={onOpenReport}
          onProbeDegradation={onProbe}
        />
      );
    });

    const tableBadges = tableRenderer.root.findAllByProps({
      'data-testid': 'codex-degradation-badge',
    });
    // Claude is filtered out; OpenAI row shows the suppressed_no_alternative badge
    expect(tableBadges).toHaveLength(1);
    expect(extractText(tableBadges[0])).toContain('已抑制：无可用替代路径');

    act(() => {
      tableBadges[0].props.onClick({ stopPropagation: vi.fn() });
    });
    expect(onOpenReport).toHaveBeenCalledWith(openaiRow, degradedSummary);
    act(() => tableRenderer.unmount());

    let gridRenderer!: ReactTestRenderer;
    act(() => {
      gridRenderer = create(
        <ProviderCardGrid
          rows={sampleRows}
          resolvedTheme="light"
          onEdit={vi.fn()}
          onDelete={vi.fn()}
          degradationsByRowKey={degradationsByRowKey}
          onOpenDegradationReport={onOpenReport}
          onProbeDegradation={onProbe}
        />
      );
    });
    const gridBadges = gridRenderer.root.findAllByProps({
      'data-testid': 'codex-degradation-badge',
    });
    expect(gridBadges).toHaveLength(1);
    const probeBtn = gridRenderer.root.findByProps({
      'data-testid': `card-codex-probe-btn-${openaiRow.key}`,
    });
    act(() => {
      probeBtn.props.onClick();
    });
    expect(onProbe).toHaveBeenCalledWith(openaiRow);
    act(() => gridRenderer.unmount());
  });

  it('shows CodexDegradationStatusCard in ProviderOverviewTab for OpenAI/Codex when Manager is available and hides in Panel Lite', () => {
    const openaiRow = sampleRows.find((r) => r.kind === 'openai')!;
    const claudeRow = sampleRows.find((r) => r.kind === 'claude')!;
    const dummyForm = {} as ProviderDrawerFormState;
    const onProbe = vi.fn();
    const onReport = vi.fn();

    let fullRenderer!: ReactTestRenderer;
    act(() => {
      fullRenderer = create(
        <ProviderOverviewTab
          row={openaiRow}
          form={dummyForm}
          usageByProvider={new Map()}
          actionsDisabled={false}
          managerServiceAvailable
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
          degradationSummary={degradedSummary}
          extensionWritable
          onProbeDegradation={onProbe}
          onOpenDegradationReport={onReport}
          onSwitchTab={vi.fn()}
        />
      );
    });
    expect(
      fullRenderer.root.findByProps({ 'data-testid': 'codex-degradation-status-card' })
    ).toBeDefined();
    act(() => {
      fullRenderer.root.findByProps({ 'data-testid': 'degradation-card-probe-btn' }).props.onClick();
      fullRenderer.root.findByProps({ 'data-testid': 'degradation-card-report-btn' }).props.onClick();
    });
    expect(onProbe).toHaveBeenCalledWith(openaiRow);
    expect(onReport).toHaveBeenCalledWith(openaiRow, degradedSummary);
    act(() => fullRenderer.unmount());

    // Panel Lite: hidden
    let liteRenderer!: ReactTestRenderer;
    act(() => {
      liteRenderer = create(
        <ProviderOverviewTab
          row={openaiRow}
          form={dummyForm}
          usageByProvider={new Map()}
          actionsDisabled={false}
          managerServiceAvailable={false}
          degradationSummary={degradedSummary}
          onSwitchTab={vi.fn()}
        />
      );
    });
    expect(
      liteRenderer.root.findAllByProps({ 'data-testid': 'codex-degradation-status-card' })
    ).toHaveLength(0);
    act(() => liteRenderer.unmount());

    // Non-Codex/OpenAI (Claude): hidden
    let claudeRenderer!: ReactTestRenderer;
    act(() => {
      claudeRenderer = create(
        <ProviderOverviewTab
          row={claudeRow}
          form={dummyForm}
          usageByProvider={new Map()}
          actionsDisabled={false}
          managerServiceAvailable
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
          onSwitchTab={vi.fn()}
        />
      );
    });
    expect(
      claudeRenderer.root.findAllByProps({ 'data-testid': 'codex-degradation-status-card' })
    ).toHaveLength(0);
    act(() => claudeRenderer.unmount());
  });
});
