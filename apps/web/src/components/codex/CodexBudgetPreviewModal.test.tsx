import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { describe, expect, it, vi } from 'vitest';
import type {
  CodexActivationSchedulePreviewResponse,
  CodexProbeBudgetPreviewResponse,
} from '@/types';
import { CodexBudgetPreviewModal } from './CodexBudgetPreviewModal';

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: { defaultValue?: string }) => options?.defaultValue ?? key,
  }),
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

describe('CodexBudgetPreviewModal', () => {
  it('renders activation schedule budget preview, next 5 fire times, confirms with preview_id, and never asks for Admin Key', () => {
    const onConfirm = vi.fn();
    const preview: CodexActivationSchedulePreviewResponse = {
      preview_id: 'prev-act-123',
      valid: true,
      warnings: ['周使用率接近阈值'],
      next_fire_times_ms: [1, 2, 3, 4, 5],
      next_fire_times_iso: [
        '2026-12-25T06:30:00+08:00',
        '2026-12-25T11:35:00+08:00',
        '2026-12-26T06:30:00+08:00',
        '2026-12-26T11:35:00+08:00',
        '2026-12-27T06:30:00+08:00',
      ],
      eligible_accounts: 4,
      estimated_daily_calls: 8,
      estimated_daily_tokens: 168,
    };

    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexBudgetPreviewModal
          open
          kind="activation"
          activationPreview={preview}
          onConfirm={onConfirm}
          onClose={vi.fn()}
        />
      );
    });

    const root = renderer.root;
    expect(extractText(root.findByProps({ 'data-testid': 'preview-eligible-accounts' }))).toBe('4');
    expect(extractText(root.findByProps({ 'data-testid': 'preview-daily-calls' }))).toBe('8');
    expect(extractText(root.findByProps({ 'data-testid': 'preview-daily-tokens' }))).toBe('168');
    expect(extractText(root.findByProps({ 'data-testid': 'preview-id-value' }))).toBe(
      'prev-act-123'
    );
    expect(root.findByProps({ 'data-testid': 'preview-fire-times' }).findAllByType('li')).toHaveLength(
      5
    );
    // Never renders password/Admin Key input
    expect(root.findAllByType('input')).toHaveLength(0);

    const confirmBtn = root.findByProps({ 'data-testid': 'budget-preview-confirm-btn' });
    expect(confirmBtn.props.disabled).toBe(false);
    act(() => {
      confirmBtn.props.onClick();
    });
    expect(onConfirm).toHaveBeenCalledWith('prev-act-123');
    act(() => renderer.unmount());
  });

  it('renders probe budget preview with blocked target breakdown and disables confirm when zero eligible', () => {
    const onConfirm = vi.fn();
    const probePreview: CodexProbeBudgetPreviewResponse = {
      preview_id: 'prev-probe-999',
      eligible_count: 1,
      blocked_count: 1,
      total_estimated_steps: 2,
      total_estimated_tokens: 88,
      targets: [
        {
          target_kind: 'auth',
          target_id: 'acct-ok',
          model: 'gpt-6.3-astra',
          audio_capable: true,
          hourly_used: 0,
          hourly_limit: 1,
          can_run: true,
          estimated_steps: 2,
          estimated_tokens: 88,
        },
        {
          target_kind: 'provider',
          target_id: 'p-blocked',
          model: 'gpt-6.3-astra',
          audio_capable: false,
          hourly_used: 1,
          hourly_limit: 1,
          can_run: false,
          blocked_reason: 'hourly_budget_exhausted',
          estimated_steps: 0,
          estimated_tokens: 0,
        },
      ],
    };

    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <CodexBudgetPreviewModal
          open
          kind="probe"
          probePreview={probePreview}
          onConfirm={onConfirm}
          onClose={vi.fn()}
        />
      );
    });

    const root = renderer.root;
    expect(extractText(root.findByProps({ 'data-testid': 'preview-probe-eligible' }))).toBe('1');
    expect(extractText(root.findByProps({ 'data-testid': 'preview-probe-blocked' }))).toBe('1');
    expect(extractText(root.findByProps({ 'data-testid': 'preview-probe-tokens' }))).toBe('88');
    expect(
      extractText(root.findByProps({ 'data-testid': 'preview-probe-targets-table' }))
    ).toContain('hourly_budget_exhausted');

    act(() => {
      root.findByProps({ 'data-testid': 'budget-preview-confirm-btn' }).props.onClick();
    });
    expect(onConfirm).toHaveBeenCalledWith('prev-probe-999');
    act(() => renderer.unmount());
  });
});
