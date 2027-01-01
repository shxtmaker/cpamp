import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { GroupPolicyResponse, GroupRoutingConfig, ProviderGroupConfig, RoutingTargetItem } from '@/types';
import sharedPreviewVectors from '../../../../../tests/fixtures/group-policy-preview-vectors.json';
import { ProviderGroupsDrawer } from './ProviderGroupsDrawer';
import {
  computePolicyDraftDigestKey,
  isHighRiskPolicyTransition,
  isPreviewConfirmationRequiredError,
  isRetryablePreviewTokenError,
} from './providerGroupsPolicy';
import { commitProviderGroupBindings, ensureProviderStaticId } from './providerGroupBinding';

const mocks = vi.hoisted(() => ({
  getGroupPolicy: vi.fn(),
  getRoutingTargets: vi.fn(),
  previewGroupPolicy: vi.fn(),
  saveGroupPolicy: vi.fn(),
  showNotification: vi.fn(),
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: { defaultValue?: string }) => options?.defaultValue ?? key,
  }),
}));

vi.mock('@/services/api/extensions', () => ({
  extensionsApi: {
    getGroupPolicy: mocks.getGroupPolicy,
    getRoutingTargets: mocks.getRoutingTargets,
    previewGroupPolicy: mocks.previewGroupPolicy,
    saveGroupPolicy: mocks.saveGroupPolicy,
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
    selector({ managementKey: 'admin-secret' }),
}));

vi.mock('@/components/ui/Drawer', () => ({
  Drawer: ({
    open,
    children,
    footer,
    title,
  }: {
    open: boolean;
    children: React.ReactNode;
    footer?: React.ReactNode;
    title?: React.ReactNode;
  }) => (open ? <div data-testid="mock-drawer">{title}{children}{footer}</div> : null),
}));

vi.mock('@/components/ui/Modal', () => ({
  Modal: ({
    open,
    children,
    footer,
    title,
  }: {
    open: boolean;
    children: React.ReactNode;
    footer?: React.ReactNode;
    title?: React.ReactNode;
  }) => (open ? <div data-testid="mock-modal">{title}{children}{footer}</div> : null),
}));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const samplePolicy: GroupPolicyResponse = {
  status: 'ok',
  server_id: 'srv-1',
  boot_id: 'boot-1',
  connection_epoch: 4,
  connection_epoch_str: '4',
  applied_rev: 3,
  applied_rev_str: '3',
  etag: '"etag-3"',
  'provider-groups': [
    {
      id: 'coding-primary',
      name: '编码主力组',
      enabled: true,
      strategy: 'weighted-round-robin',
      'fallback-groups': ['coding-backup'],
      members: [{ kind: 'provider', id: 'p_openrouter', weight: 3, enabled: true }],
    },
    {
      id: 'coding-backup',
      name: '编码备用组',
      enabled: true,
      strategy: 'round-robin',
      'fallback-groups': [],
      members: [],
    },
  ],
  'group-routing': {
    enabled: true,
    'max-attempts': 3,
    'reserve-backup-attempt': true,
    'allow-group-prefix': true,
    'default-group': 'coding-primary',
    'unbound-policy': 'default',
    'model-rules': [{ match: 'deepseek-*', group: 'coding-primary' }],
    'client-key-bindings': [],
  },
};

const sampleTargets: RoutingTargetItem[] = [
  {
    target_id: 'p_openrouter',
    static_id: 'p_openrouter',
    target_kind: 'provider',
    provider: 'openai-compatibility',
    display_name: 'OpenRouter',
    binding_rev: 'rev-1',
    disabled: false,
    available: true,
  },
];

const flush = async () => {
  await act(async () => {
    await Promise.resolve();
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

interface SharedVectorSnapshot {
  'provider-groups': ProviderGroupConfig[];
  'group-routing': GroupRoutingConfig;
}

const toPolicyState = (snapshot: SharedVectorSnapshot | null) =>
  snapshot
    ? {
        groups: snapshot['provider-groups'],
        routing: snapshot['group-routing'],
      }
    : null;

describe('F07 shared high-risk preview transition vectors & helpers', () => {
  it('matches the shared HTTP 428 preview_required contract from tests/fixtures', () => {
    expect(sharedPreviewVectors.schema_version).toBe(1);
    expect(sharedPreviewVectors.http_428_preview_required_contract).toEqual({
      status: 428,
      error: 'preview_confirmation_required',
      code: 'preview_confirmation_required',
      preview_required: true,
    });
    expect(sharedPreviewVectors.vectors.length).toBeGreaterThanOrEqual(13);
  });

  it.each(sharedPreviewVectors.vectors)(
    'vector [$id]: preview_required=$preview_required',
    (vector) => {
      const actual = isHighRiskPolicyTransition(
        toPolicyState(vector.initial as SharedVectorSnapshot | null),
        toPolicyState(vector.draft as SharedVectorSnapshot)!
      );
      expect(actual).toBe(vector.preview_required);
    }
  );

  it('classifies HTTP 428 preview_confirmation_required separately from missing If-Match precondition_required', () => {
    expect(
      isPreviewConfirmationRequiredError({
        status: 428,
        code: 'preview_confirmation_required',
        data: {
          error: 'preview_confirmation_required',
          code: 'preview_confirmation_required',
          preview_required: true,
        },
      })
    ).toBe(true);

    expect(
      isPreviewConfirmationRequiredError({
        status: 428,
        code: 'precondition_required',
        data: {
          error: 'precondition_required',
          code: 'precondition_required',
        },
      })
    ).toBe(false);

    expect(
      isRetryablePreviewTokenError({
        status: 409,
        code: 'preview_expired',
        data: { error: 'preview_expired', code: 'preview_expired', preview_required: true },
      })
    ).toBe(true);
  });

  it('changes policy digest key when any digest-relevant field changes', () => {
    const base = computePolicyDraftDigestKey(
      samplePolicy['provider-groups'],
      samplePolicy['group-routing']
    );
    const updated = computePolicyDraftDigestKey(samplePolicy['provider-groups'], {
      ...samplePolicy['group-routing'],
      'max-attempts': 5,
    });
    expect(updated).not.toBe(base);
  });
});

describe('ProviderGroupsDrawer & single-transaction group binding', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mocks.getGroupPolicy.mockResolvedValue(samplePolicy);
    mocks.getRoutingTargets.mockResolvedValue({
      status: 'ok',
      server_id: 'srv-1',
      applied_rev: 3,
      targets: sampleTargets,
    });
    mocks.previewGroupPolicy.mockResolvedValue({
      preview_id: 'prev-high-risk-1',
      valid: true,
      warnings: ['切换至 unbound-policy: deny 将阻断未绑定客户端'],
      errors: [],
      affected_clients: ['c_legacy_1'],
      resolved_chain: ['coding-primary', 'coding-backup'],
    });
    mocks.saveGroupPolicy.mockResolvedValue({
      ...samplePolicy,
      applied_rev: 4,
      etag: '"etag-4"',
    });
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('detects high-risk transitions including default -> deny and disabled+deny -> enabled+deny', () => {
    expect(
      isHighRiskPolicyTransition(
        { groups: samplePolicy['provider-groups'], routing: samplePolicy['group-routing'] },
        {
          groups: samplePolicy['provider-groups'],
          routing: { ...samplePolicy['group-routing'], 'unbound-policy': 'deny' },
        }
      )
    ).toBe(true);

    expect(
      isHighRiskPolicyTransition(
        {
          groups: samplePolicy['provider-groups'],
          routing: {
            ...samplePolicy['group-routing'],
            enabled: false,
            'unbound-policy': 'deny',
          },
        },
        {
          groups: samplePolicy['provider-groups'],
          routing: {
            ...samplePolicy['group-routing'],
            enabled: true,
            'unbound-policy': 'deny',
          },
        }
      )
    ).toBe(true);

    expect(
      isHighRiskPolicyTransition(
        { groups: samplePolicy['provider-groups'], routing: samplePolicy['group-routing'] },
        {
          groups: samplePolicy['provider-groups'],
          routing: { ...samplePolicy['group-routing'], 'max-attempts': 4 },
        }
      )
    ).toBe(false);
  });

  it('opens impact preview confirmation modal on default -> deny switch and submits with preview_id', async () => {
    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <ProviderGroupsDrawer
          open
          onClose={vi.fn()}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          writable
        />
      );
    });
    await flush();

    // Switch unbound-policy from default -> deny via Select
    const unboundSelect = renderer.root
      .findAll((node) => node.props?.ariaLabel === '未绑定客户端策略')[0];
    expect(unboundSelect).toBeDefined();

    await act(async () => {
      unboundSelect.props.onChange('deny');
    });

    // Click Save -> triggers /routing/preview and opens high-risk confirmation modal instead of direct PUT
    const saveBtn = renderer.root.findByProps({ 'data-testid': 'groups-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    expect(mocks.previewGroupPolicy).toHaveBeenCalledTimes(1);
    expect(mocks.saveGroupPolicy).not.toHaveBeenCalled();

    const riskModal = renderer.root.findByProps({ 'data-testid': 'groups-high-risk-modal' });
    expect(extractText(riskModal)).toContain('c_legacy_1');

    // Confirm high-risk modal -> saves with preview_id and ETag without asking for Admin Key
    const confirmBtn = renderer.root.findByProps({ 'data-testid': 'groups-high-risk-confirm-btn' });
    await act(async () => {
      await confirmBtn.props.onClick();
    });

    expect(mocks.saveGroupPolicy).toHaveBeenCalledTimes(1);
    expect(mocks.saveGroupPolicy).toHaveBeenCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        etag: '"etag-3"',
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_connection_epoch: 4,
        expected_applied_rev: 3,
        preview_id: 'prev-high-risk-1',
        'group-routing': expect.objectContaining({ 'unbound-policy': 'deny' }),
      }),
      expect.any(AbortSignal)
    );

    act(() => renderer.unmount());
  });

  it('opens impact preview confirmation modal on disabled+deny -> enabled+deny re-enable transition', async () => {
    mocks.getGroupPolicy.mockResolvedValue({
      ...samplePolicy,
      'group-routing': {
        ...samplePolicy['group-routing'],
        enabled: false,
        'unbound-policy': 'deny',
      },
    });

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <ProviderGroupsDrawer
          open
          onClose={vi.fn()}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          writable
        />
      );
    });
    await flush();

    // Toggle global group routing enabled from false -> true while unbound-policy stays deny
    const enabledToggle = renderer.root.findAll(
      (node) => node.props?.label === '未开启' && typeof node.props?.onChange === 'function'
    )[0];
    expect(enabledToggle).toBeDefined();

    await act(async () => {
      enabledToggle.props.onChange(true);
    });

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'groups-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    expect(mocks.previewGroupPolicy).toHaveBeenCalledTimes(1);
    expect(mocks.saveGroupPolicy).not.toHaveBeenCalled();
    expect(renderer.root.findByProps({ 'data-testid': 'groups-high-risk-modal' })).toBeDefined();

    const confirmBtn = renderer.root.findByProps({ 'data-testid': 'groups-high-risk-confirm-btn' });
    await act(async () => {
      await confirmBtn.props.onClick();
    });

    expect(mocks.saveGroupPolicy).toHaveBeenCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        etag: '"etag-3"',
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_connection_epoch: 4,
        preview_id: 'prev-high-risk-1',
        'group-routing': expect.objectContaining({ enabled: true, 'unbound-policy': 'deny' }),
      }),
      expect.any(AbortSignal)
    );

    act(() => renderer.unmount());
  });

  it('clears stale previewResult immediately when draft is edited and omits preview_id on normal save', async () => {
    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <ProviderGroupsDrawer
          open
          onClose={vi.fn()}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          writable
        />
      );
    });
    await flush();

    // 1. User runs manual preview
    const previewBtn = renderer.root.findByProps({ 'data-testid': 'groups-preview-btn' });
    await act(async () => {
      await previewBtn.props.onClick();
    });
    expect(mocks.previewGroupPolicy).toHaveBeenCalledTimes(1);
    expect(renderer.root.findAllByProps({ 'data-testid': 'groups-preview-result' })).toHaveLength(1);

    // 2. User edits a digest-relevant draft field (max-attempts 3 -> 5)
    const maxAttemptsInput = renderer.root
      .findAllByType('input')
      .find((node) => node.props.type === 'number' && node.props.value === 3);
    expect(maxAttemptsInput).toBeDefined();

    await act(async () => {
      maxAttemptsInput!.props.onChange({ target: { value: '5' } });
    });

    // Stale preview result must disappear immediately
    expect(renderer.root.findAllByProps({ 'data-testid': 'groups-preview-result' })).toHaveLength(0);

    // 3. Click Save -> normal save must NOT attach stale preview_id
    const saveBtn = renderer.root.findByProps({ 'data-testid': 'groups-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });

    expect(mocks.saveGroupPolicy).toHaveBeenCalledTimes(1);
    const savedPayload = mocks.saveGroupPolicy.mock.calls[0][2] as Record<string, unknown>;
    expect(savedPayload.preview_id).toBeUndefined();
    expect((savedPayload['group-routing'] as GroupRoutingConfig)['max-attempts']).toBe(5);

    act(() => renderer.unmount());
  });

  it('retains draft and auto-opens preview confirmation modal when PUT returns HTTP 428 preview_confirmation_required', async () => {
    const err428 = Object.assign(new Error('high-risk routing transition requires preview confirmation'), {
      name: 'ExtensionsApiError',
      status: 428,
      code: 'preview_confirmation_required',
      data: {
        error: 'preview_confirmation_required',
        code: 'preview_confirmation_required',
        message: 'high-risk routing transition requires preview confirmation',
        preview_required: true,
      },
    });
    mocks.saveGroupPolicy
      .mockRejectedValueOnce(err428)
      .mockResolvedValueOnce({
        ...samplePolicy,
        applied_rev: 4,
        etag: '"etag-4"',
        'group-routing': { ...samplePolicy['group-routing'], 'max-attempts': 6 },
      });
    mocks.previewGroupPolicy.mockResolvedValueOnce({
      preview_id: 'prev-428-recovery',
      valid: true,
      warnings: ['服务端要求高危影响确认'],
      errors: [],
      affected_clients: ['c_recovered'],
      resolved_chain: ['coding-primary'],
    });

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <ProviderGroupsDrawer
          open
          onClose={vi.fn()}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          writable
        />
      );
    });
    await flush();

    // Edit max-attempts (appears non-high-risk client-side, so Save directly invokes PUT)
    const maxAttemptsInput = renderer.root
      .findAllByType('input')
      .find((node) => node.props.type === 'number' && node.props.value === 3)!;
    await act(async () => {
      maxAttemptsInput.props.onChange({ target: { value: '6' } });
    });

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'groups-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });
    await flush();

    // 428 triggered automatic preview + opened confirmation modal while keeping draft intact
    expect(mocks.saveGroupPolicy).toHaveBeenCalledTimes(1);
    expect(mocks.previewGroupPolicy).toHaveBeenCalledTimes(1);
    expect(mocks.previewGroupPolicy).toHaveBeenCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_connection_epoch: 4,
        'group-routing': expect.objectContaining({ 'max-attempts': 6 }),
      }),
      expect.any(AbortSignal)
    );
    expect(mocks.showNotification).not.toHaveBeenCalledWith(expect.anything(), 'error');

    const riskModal = renderer.root.findByProps({ 'data-testid': 'groups-high-risk-modal' });
    expect(extractText(riskModal)).toContain('c_recovered');

    // Confirming submits retained draft with the newly obtained preview_id
    const confirmBtn = renderer.root.findByProps({ 'data-testid': 'groups-high-risk-confirm-btn' });
    await act(async () => {
      await confirmBtn.props.onClick();
    });

    expect(mocks.saveGroupPolicy).toHaveBeenCalledTimes(2);
    expect(mocks.saveGroupPolicy).toHaveBeenLastCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        etag: '"etag-3"',
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_connection_epoch: 4,
        preview_id: 'prev-428-recovery',
        'group-routing': expect.objectContaining({ 'max-attempts': 6 }),
      }),
      expect.any(AbortSignal)
    );

    act(() => renderer.unmount());
  });

  it('refreshes preview automatically when confirmation times out with HTTP 409 preview_expired', async () => {
    const err409Expired = Object.assign(new Error('routing preview_id has expired; run preview again'), {
      name: 'ExtensionsApiError',
      status: 409,
      code: 'preview_expired',
      data: {
        error: 'preview_expired',
        code: 'preview_expired',
        preview_required: true,
      },
    });
    mocks.previewGroupPolicy
      .mockResolvedValueOnce({
        preview_id: 'prev-expired-1',
        valid: true,
        warnings: ['第一次预览'],
        errors: [],
        affected_clients: ['c_legacy_1'],
        resolved_chain: ['coding-primary'],
      })
      .mockResolvedValueOnce({
        preview_id: 'prev-fresh-2',
        valid: true,
        warnings: ['刷新后的预览'],
        errors: [],
        affected_clients: ['c_legacy_1'],
        resolved_chain: ['coding-primary'],
      });
    mocks.saveGroupPolicy
      .mockRejectedValueOnce(err409Expired)
      .mockResolvedValueOnce({
        ...samplePolicy,
        applied_rev: 4,
        etag: '"etag-4"',
        'group-routing': { ...samplePolicy['group-routing'], 'unbound-policy': 'deny' },
      });

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <ProviderGroupsDrawer
          open
          onClose={vi.fn()}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          writable
        />
      );
    });
    await flush();

    const unboundSelect = renderer.root.findAll(
      (node) => node.props?.ariaLabel === '未绑定客户端策略'
    )[0];
    await act(async () => {
      unboundSelect.props.onChange('deny');
    });

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'groups-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });
    expect(mocks.previewGroupPolicy).toHaveBeenCalledTimes(1);

    // First confirm fails with 409 preview_expired -> auto-refreshes preview and keeps modal open
    const confirmBtn1 = renderer.root.findByProps({ 'data-testid': 'groups-high-risk-confirm-btn' });
    await act(async () => {
      await confirmBtn1.props.onClick();
    });
    await flush();

    expect(mocks.previewGroupPolicy).toHaveBeenCalledTimes(2);
    expect(renderer.root.findByProps({ 'data-testid': 'groups-high-risk-notice' })).toBeDefined();

    // Second confirm uses fresh preview_id and succeeds
    const confirmBtn2 = renderer.root.findByProps({ 'data-testid': 'groups-high-risk-confirm-btn' });
    await act(async () => {
      await confirmBtn2.props.onClick();
    });

    expect(mocks.saveGroupPolicy).toHaveBeenLastCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        preview_id: 'prev-fresh-2',
        'group-routing': expect.objectContaining({ 'unbound-policy': 'deny' }),
      }),
      expect.any(AbortSignal)
    );

    act(() => renderer.unmount());
  });

  it('does not trigger preview modal on HTTP 428 precondition_required (missing If-Match)', async () => {
    const err428MissingIfMatch = Object.assign(
      new Error('strong If-Match precondition is required'),
      {
        name: 'ExtensionsApiError',
        status: 428,
        code: 'precondition_required',
        data: {
          error: 'precondition_required',
          code: 'precondition_required',
          message: 'strong If-Match precondition is required',
        },
      }
    );
    mocks.saveGroupPolicy.mockRejectedValueOnce(err428MissingIfMatch);

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <ProviderGroupsDrawer
          open
          onClose={vi.fn()}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          writable
        />
      );
    });
    await flush();

    const saveBtn = renderer.root.findByProps({ 'data-testid': 'groups-save-btn' });
    await act(async () => {
      await saveBtn.props.onClick();
    });
    await flush();

    expect(mocks.previewGroupPolicy).not.toHaveBeenCalled();
    expect(renderer.root.findAllByProps({ 'data-testid': 'groups-high-risk-modal' })).toHaveLength(0);
    expect(mocks.showNotification).toHaveBeenCalledWith(
      expect.stringContaining('strong If-Match precondition is required'),
      'error'
    );

    act(() => renderer.unmount());
  });

  it('clears previous connection groups immediately when managerServiceBase changes while new fetch is pending', async () => {
    let resolveSecondPolicy!: (value: GroupPolicyResponse) => void;
    let resolveSecondTargets!: (value: {
      status: string;
      server_id: string;
      applied_rev: number;
      targets: RoutingTargetItem[];
    }) => void;

    mocks.getGroupPolicy
      .mockResolvedValueOnce(samplePolicy)
      .mockImplementationOnce(
        () =>
          new Promise<GroupPolicyResponse>((resolve) => {
            resolveSecondPolicy = resolve;
          })
      );
    mocks.getRoutingTargets
      .mockResolvedValueOnce({
        status: 'ok',
        server_id: 'srv-1',
        applied_rev: 3,
        targets: sampleTargets,
      })
      .mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveSecondTargets = resolve;
          })
      );

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <ProviderGroupsDrawer
          open
          onClose={vi.fn()}
          managerServiceAvailable
          managerServiceBase="https://conn-a.example/api/v2/cpamp"
          writable
        />
      );
    });
    await flush();

    expect(renderer.root.findAllByProps({ 'data-testid': 'group-card-coding-primary' })).toHaveLength(
      1
    );

    // Switch connection to conn-b while conn-b fetch is still pending
    await act(async () => {
      renderer.update(
        <ProviderGroupsDrawer
          open
          onClose={vi.fn()}
          managerServiceAvailable
          managerServiceBase="https://conn-b.example/api/v2/cpamp"
          writable
        />
      );
    });

    // Previous connection's groups must be hidden immediately
    expect(renderer.root.findAllByProps({ 'data-testid': 'group-card-coding-primary' })).toHaveLength(
      0
    );

    await act(async () => {
      resolveSecondPolicy({
        ...samplePolicy,
        server_id: 'srv-2',
        etag: '"etag-b"',
        'provider-groups': [
          {
            id: 'conn-b-group',
            name: 'Conn B Group',
            enabled: true,
            strategy: 'round-robin',
            'fallback-groups': [],
            members: [],
          },
        ],
      });
      resolveSecondTargets({
        status: 'ok',
        server_id: 'srv-2',
        applied_rev: 1,
        targets: [],
      });
    });
    await flush();

    expect(renderer.root.findAllByProps({ 'data-testid': 'group-card-conn-b-group' })).toHaveLength(
      1
    );

    act(() => renderer.unmount());
  });

  it('displays bootstrap load error when switching from Connection A to Connection B and B fails to load', async () => {
    mocks.getGroupPolicy
      .mockResolvedValueOnce(samplePolicy)
      .mockRejectedValueOnce(new Error('HTTP 503 Connection B unavailable'));
    mocks.getRoutingTargets
      .mockResolvedValueOnce({
        status: 'ok',
        server_id: 'srv-1',
        applied_rev: 3,
        targets: sampleTargets,
      })
      .mockRejectedValueOnce(new Error('HTTP 503 Connection B unavailable'));

    let renderer!: ReactTestRenderer;
    await act(async () => {
      renderer = create(
        <ProviderGroupsDrawer
          open
          onClose={vi.fn()}
          managerServiceAvailable
          managerServiceBase="https://conn-a.example/api/v2/cpamp"
          writable
        />
      );
    });
    await flush();

    expect(renderer.root.findAllByProps({ 'data-testid': 'group-card-coding-primary' })).toHaveLength(
      1
    );

    // Switch to Connection B whose initial load fails
    await act(async () => {
      renderer.update(
        <ProviderGroupsDrawer
          open
          onClose={vi.fn()}
          managerServiceAvailable
          managerServiceBase="https://conn-b.example/api/v2/cpamp"
          writable
        />
      );
    });
    await flush();

    // Connection A groups stay cleared AND Connection B's load error banner is visible!
    expect(renderer.root.findAllByProps({ 'data-testid': 'group-card-coding-primary' })).toHaveLength(
      0
    );
    const errorBanner = renderer.root.findByProps({ 'data-testid': 'groups-load-error-banner' });
    expect(extractText(errorBanner)).toContain('HTTP 503 Connection B unavailable');
    expect(renderer.root.findByProps({ 'data-testid': 'groups-save-btn' }).props.disabled).toBe(
      true
    );

    act(() => renderer.unmount());
  });

  it('atomically commits provider static_id group bindings in one group-policy PUT', async () => {
    const generatedId = ensureProviderStaticId(undefined, 'openai', 'My Gateway');
    expect(generatedId).toMatch(/^p_my_gateway_/);
    expect(ensureProviderStaticId('p_existing', 'openai', 'Ignored')).toBe('p_existing');

    await commitProviderGroupBindings({
      managerServiceBase: 'https://panel.example/api/v2/cpamp',
      managementKey: 'admin-secret',
      policy: { ...samplePolicy, connection_epoch: 4, connection_epoch_str: '4' },
      staticId: 'p_new_static',
      expectedBindingRev: 'rev-new-1',
      providerName: 'New Site',
      selectedGroupIds: ['coding-backup'],
    });

    expect(mocks.saveGroupPolicy).toHaveBeenCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        etag: '"etag-3"',
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_connection_epoch: 4,
        expected_applied_rev: 3,
        provider_bindings: [
          {
            kind: 'provider',
            static_id: 'p_new_static',
            expected_binding_rev: 'rev-new-1',
            name: 'New Site',
          },
        ],
        'provider-groups': expect.arrayContaining([
          expect.objectContaining({
            id: 'coding-backup',
            members: [
              expect.objectContaining({
                kind: 'provider',
                id: 'p_new_static',
              }),
            ],
          }),
        ]),
      }),
      undefined
    );
  });

  it('Stage 5 (V05): fails closed with ZERO preview/PUT requests when connection_epoch, server_id, or boot_id is missing, and aborts in-flight PUT on unmount', async () => {
    const missingPreconditionCases: Array<{
      name: string;
      policy: GroupPolicyResponse;
    }> = [
      {
        name: 'missing connection_epoch',
        policy: {
          ...samplePolicy,
          connection_epoch: undefined,
          connection_epoch_str: undefined,
        },
      },
      {
        name: 'missing server_id',
        policy: {
          ...samplePolicy,
          server_id: '',
        },
      },
      {
        name: 'missing boot_id',
        policy: {
          ...samplePolicy,
          boot_id: '',
        },
      },
    ];

    for (const testCase of missingPreconditionCases) {
      vi.clearAllMocks();
      mocks.getGroupPolicy.mockResolvedValueOnce(testCase.policy);
      mocks.getRoutingTargets.mockResolvedValueOnce({
        status: 'ok',
        server_id: testCase.policy.server_id,
        boot_id: testCase.policy.boot_id,
        applied_rev: 3,
        targets: sampleTargets,
      });

      let renderer!: ReactTestRenderer;
      await act(async () => {
        renderer = create(
          <ProviderGroupsDrawer
            open
            onClose={vi.fn()}
            managerServiceAvailable
            managerServiceBase="https://panel.example/api/v2/cpamp"
            writable
          />
        );
      });
      await flush();

      await act(async () => {
        await renderer.root.findByProps({ 'data-testid': 'groups-preview-btn' }).props.onClick();
      });
      await act(async () => {
        await renderer.root.findByProps({ 'data-testid': 'groups-save-btn' }).props.onClick();
      });

      expect(mocks.previewGroupPolicy, testCase.name).not.toHaveBeenCalled();
      expect(mocks.saveGroupPolicy, testCase.name).not.toHaveBeenCalled();
      expect(
        renderer.root.findAllByProps({ 'data-testid': 'groups-conflict-banner' }),
        testCase.name
      ).toHaveLength(1);

      act(() => renderer.unmount());
    }

    // Abort in-flight save on unmount
    vi.clearAllMocks();
    mocks.getGroupPolicy.mockResolvedValueOnce(samplePolicy);
    mocks.getRoutingTargets.mockResolvedValueOnce({
      status: 'ok',
      server_id: 'srv-1',
      boot_id: 'boot-1',
      connection_epoch: 4,
      connection_epoch_str: '4',
      applied_rev: 3,
      targets: sampleTargets,
    });
    let capturedSignal: AbortSignal | undefined;
    let resolveSave!: (val: GroupPolicyResponse) => void;
    mocks.saveGroupPolicy.mockImplementationOnce(
      (_base: string, _key: string, _payload: unknown, signal?: AbortSignal) => {
        capturedSignal = signal;
        return new Promise<GroupPolicyResponse>((res) => {
          resolveSave = res;
        });
      }
    );

    const onSaved = vi.fn();
    let unmountRenderer!: ReactTestRenderer;
    await act(async () => {
      unmountRenderer = create(
        <ProviderGroupsDrawer
          open
          onClose={vi.fn()}
          managerServiceAvailable
          managerServiceBase="https://panel.example/api/v2/cpamp"
          writable
          onSaved={onSaved}
        />
      );
    });
    await flush();

    const savePromise = unmountRenderer.root
      .findByProps({ 'data-testid': 'groups-save-btn' })
      .props.onClick();
    await flush();
    expect(capturedSignal).toBeDefined();
    expect(capturedSignal?.aborted).toBe(false);

    act(() => unmountRenderer.unmount());
    expect(capturedSignal?.aborted).toBe(true);

    resolveSave({ ...samplePolicy, etag: '"etag-4"', applied_rev: 4 });
    await act(async () => {
      await savePromise;
    });
    expect(onSaved).not.toHaveBeenCalled();
  });
});
