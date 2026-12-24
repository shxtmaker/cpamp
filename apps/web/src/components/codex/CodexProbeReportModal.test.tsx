import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import type { CodexProbeRunRecord } from '@/types';
import { CodexProbeReportModal } from './CodexProbeReportModal';

const mocks = vi.hoisted(() => ({
  getCodexProbeRun: vi.fn(),
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: { defaultValue?: string }) => options?.defaultValue ?? key,
    i18n: { language: 'zh-CN' },
  }),
}));

vi.mock('@/services/api/extensions', () => ({
  extensionsApi: {
    getCodexProbeRun: mocks.getCodexProbeRun,
  },
}));

vi.mock('@/stores', () => ({
  useAuthStore: (selector: (state: { managementKey: string }) => unknown) =>
    selector({ managementKey: 'admin-key' }),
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

const extractText = (node: ReactTestInstance): string =>
  node.children
    .map((child) =>
      typeof child === 'string' || typeof child === 'number' ? String(child) : extractText(child)
    )
    .join(' ');

const flush = async () => {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
  });
};

const sampleDegradedRun: CodexProbeRunRecord = {
  run_id: 'probe-run-42',
  target_kind: 'provider',
  target_id: 'p_openai_relay',
  display_name: 'OpenAI Relay Primary',
  model: 'gpt-6.3-astra',
  trigger_source: 'manual',
  status: 'completed',
  verdict: 'confirmed_degraded',
  text_step_status: 'completed',
  text_top_p: 0.98,
  text_top_p_ok: false,
  text_latency_ms: 412,
  text_input_tokens: 18,
  text_output_tokens: 3,
  audio_capable: true,
  audio_step_status: 'audio_degraded',
  audio_reply: 'SILENCE',
  audio_http_status: 422,
  audio_latency_ms: 635,
  audio_input_tokens: 62,
  audio_output_tokens: 5,
  response_model: 'gpt-6.3-astra-2026-04-01',
  service_tier: 'flex',
  safety_buffering_enabled: true,
  safety_buffering_faster_model: 'gpt-6.3-mini',
  cf_ray: '93a1b2c3d4e5f678-NRT',
  cf_ray_pop: 'NRT',
  action_taken: 'suppressed_no_alternative',
  suppressed_reason: '所有备用组均无健康替代节点',
  detail_json: '{"note":"audio modality rejected"}',
  started_at_ms: 1_760_000_000_000,
  finished_at_ms: 1_760_000_001_200,
  updated_at_ms: 1_760_000_001_200,
};

describe('CodexProbeReportModal', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  it('renders complete dual-probe fields: top_p, audio verdict, latency, tokens, service_tier, safety-buffering, cf-ray & suppressed action', () => {
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexProbeReportModal open onClose={vi.fn()} run={sampleDegradedRun} />
      );
    });

    const root = renderer.root;
    expect(extractText(root.findByProps({ 'data-testid': 'probe-verdict-pill' }))).toContain(
      '确认降智'
    );
    expect(extractText(root.findByProps({ 'data-testid': 'probe-action-pill' }))).toContain(
      '已抑制：无可用替代路径'
    );
    expect(extractText(root.findByProps({ 'data-testid': 'probe-suppressed-banner' }))).toContain(
      '所有备用组均无健康替代节点'
    );

    // Text probe section
    expect(extractText(root.findByProps({ 'data-testid': 'probe-text-top-p' }))).toContain('0.98');
    expect(extractText(root.findByProps({ 'data-testid': 'probe-text-top-p' }))).toContain('✗');
    expect(extractText(root.findByProps({ 'data-testid': 'probe-text-latency' }))).toContain(
      '412 ms'
    );
    expect(extractText(root.findByProps({ 'data-testid': 'probe-text-tokens' }))).toContain(
      '18 / 3'
    );

    // Audio probe section
    expect(extractText(root.findByProps({ 'data-testid': 'probe-audio-status-pill' }))).toContain(
      'audio_degraded'
    );
    expect(extractText(root.findByProps({ 'data-testid': 'probe-audio-capable' }))).toContain(
      'audio_capable'
    );
    expect(extractText(root.findByProps({ 'data-testid': 'probe-audio-reply' }))).toContain(
      'SILENCE'
    );
    expect(extractText(root.findByProps({ 'data-testid': 'probe-audio-http-status' }))).toContain(
      'HTTP 422'
    );
    expect(extractText(root.findByProps({ 'data-testid': 'probe-audio-latency' }))).toContain(
      '635 ms'
    );
    expect(extractText(root.findByProps({ 'data-testid': 'probe-audio-tokens' }))).toContain(
      '62 / 5'
    );

    // Metadata section
    expect(extractText(root.findByProps({ 'data-testid': 'probe-meta-response-model' }))).toContain(
      'gpt-6.3-astra-2026-04-01'
    );
    expect(extractText(root.findByProps({ 'data-testid': 'probe-meta-service-tier' }))).toContain(
      'flex'
    );
    expect(
      extractText(root.findByProps({ 'data-testid': 'probe-meta-safety-buffering' }))
    ).toContain('true');
    expect(extractText(root.findByProps({ 'data-testid': 'probe-meta-faster-model' }))).toContain(
      'gpt-6.3-mini'
    );
    expect(extractText(root.findByProps({ 'data-testid': 'probe-meta-cf-ray' }))).toContain(
      '93a1b2c3d4e5f678-NRT'
    );
    expect(extractText(root.findByProps({ 'data-testid': 'probe-meta-cf-ray' }))).toContain(
      'PoP: NRT'
    );

    act(() => renderer.unmount());
  });

  it('loads run detail by runId and gracefully handles trial_hold_uninitialized', async () => {
    mocks.getCodexProbeRun.mockResolvedValueOnce({
      status: 'trial_hold_uninitialized',
      item: null,
    });

    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexProbeReportModal
          open
          onClose={vi.fn()}
          runId="run-trial"
          managerServiceBase="http://127.0.0.1:18317/api/v2/cpamp"
        />
      );
    });
    await flush();

    expect(mocks.getCodexProbeRun).toHaveBeenCalledWith(
      'http://127.0.0.1:18317/api/v2/cpamp',
      'admin-key',
      'run-trial',
      expect.any(AbortSignal)
    );
    const banner = renderer.root.findByProps({ 'data-testid': 'trial-hold-banner' });
    expect(extractText(banner)).toContain('trial_hold_uninitialized');
    act(() => renderer.unmount());
  });
});
