import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { GroupPolicyResponse, RoutingTargetItem } from '@/types';
import { ProviderGroupsDrawer } from './ProviderGroupsDrawer';
import { isHighRiskPolicyTransition } from './providerGroupsPolicy';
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
  applied_rev: 3,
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
  });
};

const extractText = (node: ReactTestInstance): string =>
  node.children
    .map((child) => (typeof child === 'string' || typeof child === 'number' ? String(child) : extractText(child)))
    .join(' ');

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

  it('detects high-risk transitions such as unbound-policy default -> deny', () => {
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
        expected_applied_rev: 3,
        preview_id: 'prev-high-risk-1',
        'group-routing': expect.objectContaining({ 'unbound-policy': 'deny' }),
      })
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
      policy: samplePolicy,
      staticId: 'p_new_static',
      providerName: 'New Site',
      selectedGroupIds: ['coding-backup'],
    });

    expect(mocks.saveGroupPolicy).toHaveBeenCalledWith(
      'https://panel.example/api/v2/cpamp',
      'admin-secret',
      expect.objectContaining({
        etag: '"etag-3"',
        expected_applied_rev: 3,
        provider_bindings: [
          {
            kind: 'provider',
            static_id: 'p_new_static',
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
      })
    );
  });
});
