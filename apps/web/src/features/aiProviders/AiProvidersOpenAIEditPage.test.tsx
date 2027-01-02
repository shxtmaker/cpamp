import { createElement, type ReactNode } from 'react';
import { act, create, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { OpenAIFormState } from '@/components/providers/types';

const mocks = vi.hoisted(() => ({
  context: null as unknown,
  authState: {
    apiBase: '',
    managementKey: '',
    connectionStatus: 'connected' as 'connected' | 'disconnected' | 'connecting' | 'error',
  },
  setForm: vi.fn(),
  setTestModel: vi.fn(),
  setTestStatus: vi.fn(),
  setTestMessage: vi.fn(),
  setDraftKeyTestStatus: vi.fn(),
  setDraftKeyTestStatuses: vi.fn(),
  resetDraftKeyTestStatuses: vi.fn(),
  handleBack: vi.fn(),
  handleSave: vi.fn(),
  mergeDiscoveredModels: vi.fn(),
  navigate: vi.fn(),
  showNotification: vi.fn(),
  showConfirmation: vi.fn(),
  apiCallRequest: vi.fn(),
}));

vi.mock('react-i18next', () => ({
  useTranslation: () => ({ t: (key: string) => key }),
}));

vi.mock('react-router-dom', () => ({
  useNavigate: () => mocks.navigate,
  useOutletContext: () => mocks.context,
}));

vi.mock('@/hooks/useEdgeSwipeBack', () => ({
  useEdgeSwipeBack: () => ({ current: null }),
}));

vi.mock('@/stores', () => ({
  useAuthStore: (selector?: (state: typeof mocks.authState) => unknown) =>
    selector ? selector(mocks.authState) : mocks.authState,
  useNotificationStore: () => ({
    showNotification: mocks.showNotification,
    showConfirmation: mocks.showConfirmation,
  }),
}));

vi.mock('@/services/api', () => ({
  apiCallApi: { request: mocks.apiCallRequest },
  getApiCallErrorDetails: () => '',
}));

vi.mock('@/components/common/SecondaryScreenShell', () => ({
  SecondaryScreenShell: ({
    children,
    floatingAction,
  }: {
    children: ReactNode;
    floatingAction?: ReactNode;
  }) => createElement('div', null, children, floatingAction),
}));

vi.mock('@/components/ui/Button', () => ({
  Button: ({
    children,
    onClick,
    disabled,
    ...props
  }: {
    children?: ReactNode;
    onClick?: () => void;
    disabled?: boolean;
  }) => createElement('button', { ...props, onClick, disabled }, children),
}));

vi.mock('@/components/ui/Card', () => ({
  Card: ({ children }: { children: ReactNode }) => createElement('div', null, children),
}));

vi.mock('@/components/ui/Input', () => ({
  Input: () => null,
}));

vi.mock('@/components/ui/HeaderInputList', () => ({
  HeaderInputList: () => null,
}));

vi.mock('@/components/ui/ModelInputList', () => ({
  ModelInputList: () => null,
}));

vi.mock('@/components/ui/InfoTooltip', () => ({
  InfoTooltip: () => null,
}));

vi.mock('@/components/ui/Select', () => ({
  Select: () => null,
}));

vi.mock('@/components/providers/CoolingPolicySelect', () => ({
  CoolingPolicySelect: () => null,
}));

vi.mock('@/components/providers', () => ({
  OpenAIKeyTestStatusIndicator: () => null,
}));

import { AiProvidersOpenAIEditPage } from './AiProvidersOpenAIEditPage';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type EditorContext = {
  form: OpenAIFormState;
  setForm: typeof mocks.setForm;
  testModel: string;
  setTestModel: typeof mocks.setTestModel;
  testStatus: 'idle' | 'loading' | 'success' | 'error';
  setTestStatus: typeof mocks.setTestStatus;
  testMessage: string;
  setTestMessage: typeof mocks.setTestMessage;
  keyTestStatuses: Array<{ status: 'idle' | 'loading' | 'success' | 'error'; message: string }>;
  setDraftKeyTestStatus: typeof mocks.setDraftKeyTestStatus;
  setDraftKeyTestStatuses: typeof mocks.setDraftKeyTestStatuses;
  resetDraftKeyTestStatuses: typeof mocks.resetDraftKeyTestStatuses;
  availableModels: string[];
  hasIndexParam: boolean;
  editIndex: number | null;
  invalidIndexParam: boolean;
  invalidIndex: boolean;
  disableControls: boolean;
  loading: boolean;
  saving: boolean;
  handleBack: typeof mocks.handleBack;
  handleSave: typeof mocks.handleSave;
  mergeDiscoveredModels: typeof mocks.mergeDiscoveredModels;
  supportsKeyHeaders?: boolean;
  supportsSubscriptionSessionHeaders?: boolean;
};

const buildContext = (apiKeyEntries: OpenAIFormState['apiKeyEntries']): EditorContext => ({
  hasIndexParam: true,
  editIndex: 0,
  invalidIndexParam: false,
  invalidIndex: false,
  disableControls: false,
  loading: false,
  saving: false,
  form: {
    name: 'openai-test',
    prefix: '',
    baseUrl: 'https://model.example/v1',
    headers: [],
    apiKeyEntries,
    modelEntries: [{ name: 'local-model', alias: '' }],
    disableCooling: 'inherit',
  },
  setForm: mocks.setForm,
  testModel: 'local-model',
  setTestModel: mocks.setTestModel,
  testStatus: 'idle',
  setTestStatus: mocks.setTestStatus,
  testMessage: '',
  setTestMessage: mocks.setTestMessage,
  keyTestStatuses: [],
  setDraftKeyTestStatus: mocks.setDraftKeyTestStatus,
  setDraftKeyTestStatuses: mocks.setDraftKeyTestStatuses,
  resetDraftKeyTestStatuses: mocks.resetDraftKeyTestStatuses,
  availableModels: ['local-model'],
  handleBack: mocks.handleBack,
  handleSave: mocks.handleSave,
  mergeDiscoveredModels: mocks.mergeDiscoveredModels,
});

const renderPage = () => {
  let renderer!: ReactTestRenderer;
  act(() => {
    renderer = create(createElement(AiProvidersOpenAIEditPage));
  });
  return renderer;
};

const findKeyInput = (renderer: ReactTestRenderer) =>
  renderer.root
    .findAllByType('input')
    .find((input) => input.props.placeholder === 'ai_providers.openai_key_placeholder');

const findActionButton = (renderer: ReactTestRenderer, label: string) =>
  renderer.root.findAllByType('button').find((button) => button.children.join('') === label);

const findSingleTestButton = (renderer: ReactTestRenderer) =>
  findActionButton(renderer, 'ai_providers.openai_test_single_action');

const findTestAllButton = (renderer: ReactTestRenderer) =>
  findActionButton(renderer, 'ai_providers.openai_test_all_action');

const editKeyAndRerender = (renderer: ReactTestRenderer, value: string) => {
  const input = findKeyInput(renderer);
  if (!input) throw new Error('API key input not found');
  act(() => {
    input.props.onChange({ target: { value } });
  });
  act(() => {
    renderer.update(createElement(AiProvidersOpenAIEditPage));
  });
};

const createDeferred = <T,>() => {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((nextResolve, nextReject) => {
    resolve = nextResolve;
    reject = nextReject;
  });
  return { promise, resolve, reject };
};

describe('AiProvidersOpenAIEditPage keyless connectivity', () => {
  beforeEach(() => {
    vi.stubGlobal('window', {
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    });
    vi.clearAllMocks();
    mocks.authState = {
      apiBase: '',
      managementKey: '',
      connectionStatus: 'connected',
    };
    mocks.apiCallRequest.mockResolvedValue({ statusCode: 200, body: '{}' });
    mocks.context = buildContext([{ apiKey: '' }]);
    mocks.setForm.mockImplementation((action) => {
      const context = mocks.context as EditorContext;
      context.form = typeof action === 'function' ? action(context.form) : action;
    });
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it.each([
    'gpt-6.1-terra',
    'gpt-6.1-sol',
    'openai:gpt-5.4',
    'ft:gpt-5-mini:org:custom:id',
    'o3-mini@latest',
  ])('tests %s without a legacy model', async (model) => {
    const context = buildContext([{ apiKey: 'test-key' }]);
    context.form.modelEntries = [{ name: model, alias: '' }];
    context.availableModels = [model];
    context.testModel = model;
    mocks.context = context;
    const renderer = renderPage();
    await act(async () => {
      await findSingleTestButton(renderer)?.props.onClick();
    });
    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(1);
    expect(mocks.apiCallRequest.mock.calls[0][1]).toEqual({ timeout: 30_000 });
    const body = JSON.parse(mocks.apiCallRequest.mock.calls[0][0].data);
    expect(body).toMatchObject({ model, max_completion_tokens: 128 });
    expect(body).not.toHaveProperty('max_tokens');
    expect(mocks.setDraftKeyTestStatus).toHaveBeenLastCalledWith(0, {
      status: 'success',
      message: '',
    });
    act(() => renderer.unmount());
  });

  it.each(['gpt-4o', 'gpt-4.1'])('preserves max_tokens: 5 for legacy model %s', async (model) => {
    const context = buildContext([{ apiKey: 'test-key' }]);
    context.form.modelEntries = [{ name: model, alias: '' }];
    context.availableModels = [model];
    context.testModel = model;
    mocks.context = context;
    const renderer = renderPage();
    await act(async () => {
      await findSingleTestButton(renderer)?.props.onClick();
    });
    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(1);
    expect(mocks.apiCallRequest.mock.calls[0][1]).toEqual({ timeout: 30_000 });
    const body = JSON.parse(mocks.apiCallRequest.mock.calls[0][0].data);
    expect(body).toMatchObject({ model, max_tokens: 5 });
    expect(body).not.toHaveProperty('max_completion_tokens');
    expect(mocks.setDraftKeyTestStatus).toHaveBeenLastCalledWith(0, {
      status: 'success',
      message: '',
    });
    act(() => renderer.unmount());
  });

  it('retries a modern model with max_tokens: 5 when the provider rejects max_completion_tokens', async () => {
    const context = buildContext([{ apiKey: 'test-key' }]);
    context.form.modelEntries = [{ name: 'gpt-6.1-sol', alias: '' }];
    context.availableModels = ['gpt-6.1-sol'];
    context.testModel = 'gpt-6.1-sol';
    mocks.context = context;
    mocks.apiCallRequest
      .mockResolvedValueOnce({
        statusCode: 400,
        hasStatusCode: true,
        header: {},
        body: { error: { message: "Unknown parameter 'max_completion_tokens'" } },
        bodyText: '',
      })
      .mockResolvedValueOnce({
        statusCode: 200,
        hasStatusCode: true,
        header: {},
        body: {},
        bodyText: '{}',
      });
    const renderer = renderPage();
    await act(async () => {
      await findSingleTestButton(renderer)?.props.onClick();
    });
    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(2);
    expect(JSON.parse(mocks.apiCallRequest.mock.calls[0][0].data)).toMatchObject({
      model: 'gpt-6.1-sol',
      max_completion_tokens: 128,
    });
    expect(JSON.parse(mocks.apiCallRequest.mock.calls[1][0].data)).toMatchObject({
      model: 'gpt-6.1-sol',
      max_tokens: 5,
    });
    expect(JSON.parse(mocks.apiCallRequest.mock.calls[1][0].data)).not.toHaveProperty(
      'max_completion_tokens'
    );
    expect(mocks.setDraftKeyTestStatus).toHaveBeenLastCalledWith(0, {
      status: 'success',
      message: '',
    });
    act(() => renderer.unmount());
  });

  it('tests all keys on a modern model and retries aliased models with 128 completion tokens', async () => {
    const context = buildContext([
      { apiKey: 'k1', proxyUrl: 'http://p1:8080' },
      { apiKey: '', authIndex: 'idx-2', proxyUrl: 'socks5://p2:1080' },
    ]);
    context.form.headers = [{ key: 'X-Org', value: 'org-1' }];
    context.form.modelEntries = [{ name: 'my-terra', alias: 'fast-terra' }];
    context.availableModels = ['my-terra'];
    context.testModel = 'my-terra';
    mocks.context = context;
    mocks.apiCallRequest
      .mockResolvedValueOnce({
        statusCode: 400,
        hasStatusCode: true,
        header: {},
        body: {
          error: {
            param: 'max_tokens',
            code: 'unsupported_parameter',
            message: 'Use max_completion_tokens instead.',
          },
        },
        bodyText: '',
      })
      .mockResolvedValueOnce({
        statusCode: 400,
        hasStatusCode: true,
        header: {},
        body: {
          error: {
            param: 'max_tokens',
            code: 'unsupported_parameter',
            message: 'Use max_completion_tokens instead.',
          },
        },
        bodyText: '',
      })
      .mockResolvedValue({
        statusCode: 200,
        hasStatusCode: true,
        header: {},
        body: {},
        bodyText: '{}',
      });
    const renderer = renderPage();
    await act(async () => {
      await findTestAllButton(renderer)?.props.onClick();
    });
    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(4);
    expect(JSON.parse(mocks.apiCallRequest.mock.calls[0][0].data)).toMatchObject({
      model: 'my-terra',
      max_tokens: 5,
    });
    expect(JSON.parse(mocks.apiCallRequest.mock.calls[2][0].data)).toMatchObject({
      model: 'my-terra',
      max_completion_tokens: 128,
    });
    expect(mocks.apiCallRequest.mock.calls[2][0]).toMatchObject({
      proxyUrl: 'http://p1:8080',
      header: { 'Content-Type': 'application/json', 'X-Org': 'org-1', Authorization: 'Bearer k1' },
    });
    expect(mocks.apiCallRequest.mock.calls[2][1]).toEqual({ timeout: 30_000 });
    expect(mocks.apiCallRequest.mock.calls[3][0]).toMatchObject({
      authIndex: 'idx-2',
      proxyUrl: 'socks5://p2:1080',
      header: { 'Content-Type': 'application/json', 'X-Org': 'org-1' },
    });
    expect(mocks.apiCallRequest.mock.calls[3][1]).toEqual({ timeout: 30_000 });
    expect(mocks.setTestStatus).toHaveBeenLastCalledWith('success');
    act(() => renderer.unmount());
  });

  it('does not retry forbidden HTTP 401, unsupported_value, or timeout errors', async () => {
    const context = buildContext([{ apiKey: 'test-key' }]);
    context.form.modelEntries = [{ name: 'gpt-5.4', alias: '' }];
    context.availableModels = ['gpt-5.4'];
    context.testModel = 'gpt-5.4';
    mocks.context = context;
    const renderer = renderPage();

    mocks.apiCallRequest.mockResolvedValueOnce({
      statusCode: 401,
      hasStatusCode: true,
      header: {},
      body: { error: { message: 'max_completion_tokens not supported' } },
      bodyText: '',
    });
    await act(async () => {
      await findSingleTestButton(renderer)?.props.onClick();
    });
    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(1);
    expect(mocks.setDraftKeyTestStatus).toHaveBeenLastCalledWith(
      0,
      expect.objectContaining({ status: 'error' })
    );

    mocks.apiCallRequest.mockClear();
    mocks.apiCallRequest.mockResolvedValueOnce({
      statusCode: 400,
      hasStatusCode: true,
      header: {},
      body: {
        error: {
          param: 'max_completion_tokens',
          code: 'unsupported_value',
          message: 'Unsupported value',
        },
      },
      bodyText: '',
    });
    await act(async () => {
      await findSingleTestButton(renderer)?.props.onClick();
    });
    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(1);
    expect(mocks.setDraftKeyTestStatus).toHaveBeenLastCalledWith(
      0,
      expect.objectContaining({ status: 'error' })
    );

    mocks.apiCallRequest.mockClear();
    mocks.apiCallRequest.mockRejectedValueOnce(new Error('timeout'));
    await act(async () => {
      await findSingleTestButton(renderer)?.props.onClick();
    });
    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(1);
    expect(mocks.setDraftKeyTestStatus).toHaveBeenLastCalledWith(
      0,
      expect.objectContaining({ status: 'error' })
    );

    act(() => renderer.unmount());
  });

  it('tests a pure keyless provider without Authorization or auth-index', async () => {
    const renderer = renderPage();
    const button = findSingleTestButton(renderer);
    expect(button).toBeDefined();
    expect(button?.props.disabled).not.toBe(true);

    await act(async () => {
      await button?.props.onClick();
    });

    expect(mocks.apiCallRequest).toHaveBeenCalledWith(
      expect.objectContaining({
        authIndex: undefined,
        proxyUrl: undefined,
        header: { 'Content-Type': 'application/json' },
      }),
      expect.anything()
    );
    mocks.apiCallRequest.mockClear();
    const testAllButton = findTestAllButton(renderer);
    expect(testAllButton).toBeDefined();
    expect(testAllButton?.props.disabled).not.toBe(true);
    await act(async () => {
      await testAllButton?.props.onClick();
    });
    expect(mocks.apiCallRequest).toHaveBeenCalledWith(
      expect.objectContaining({
        authIndex: undefined,
        proxyUrl: undefined,
        header: { 'Content-Type': 'application/json' },
      }),
      expect.anything()
    );

    act(() => renderer.unmount());
  });

  it.each([
    ['keyless credential', '', 'old-keyless-index'],
    ['keyed credential', 'old-key', 'old-key-index'],
  ])('uses the newly entered literal key after editing a %s', async (_label, apiKey, authIndex) => {
    mocks.context = buildContext([
      {
        apiKey,
        authIndex,
        proxyUrl: 'socks5://proxy.example:1080',
      },
    ]);
    const renderer = renderPage();

    editKeyAndRerender(renderer, 'new-real-key');

    const context = mocks.context as EditorContext;
    expect(context.form.apiKeyEntries[0]).toMatchObject({
      apiKey: 'new-real-key',
      authIndex: '',
    });

    const button = findSingleTestButton(renderer);
    await act(async () => {
      await button?.props.onClick();
    });

    expect(mocks.apiCallRequest).toHaveBeenCalledWith(
      expect.objectContaining({
        authIndex: undefined,
        proxyUrl: 'socks5://proxy.example:1080',
        header: {
          'Content-Type': 'application/json',
          Authorization: 'Bearer new-real-key',
        },
      }),
      expect.anything()
    );
    act(() => renderer.unmount());
  });

  it('aborts fallback request and suppresses status updates when unmounted while first probe is pending', async () => {
    mocks.authState = {
      apiBase: 'http://cpa-a.local:8317',
      managementKey: 'key-a',
      connectionStatus: 'connected',
    };
    const context = buildContext([{ apiKey: 'test-key' }]);
    context.form.modelEntries = [{ name: 'gpt-6.1-sol', alias: '' }];
    context.availableModels = ['gpt-6.1-sol'];
    context.testModel = 'gpt-6.1-sol';
    mocks.context = context;

    const deferred = createDeferred<{
      statusCode: number;
      hasStatusCode: boolean;
      header: Record<string, string[]>;
      body: unknown;
      bodyText: string;
    }>();
    mocks.apiCallRequest.mockReturnValueOnce(deferred.promise);

    const renderer = renderPage();
    let testPromise!: Promise<unknown>;
    await act(async () => {
      testPromise = Promise.resolve(findSingleTestButton(renderer)?.props.onClick());
      await Promise.resolve();
    });

    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(1);
    expect(mocks.apiCallRequest.mock.calls[0][1]).toEqual({
      baseURL: 'http://cpa-a.local:8317/v0/management',
      headers: { Authorization: 'Bearer key-a' },
      cpampScopedRequest: true,
      timeout: 30_000,
    });
    expect(mocks.setDraftKeyTestStatus).toHaveBeenCalledWith(0, { status: 'loading', message: '' });

    mocks.setDraftKeyTestStatus.mockClear();
    mocks.setTestStatus.mockClear();
    mocks.setTestMessage.mockClear();
    mocks.showNotification.mockClear();

    act(() => renderer.unmount());

    await act(async () => {
      deferred.resolve({
        statusCode: 400,
        hasStatusCode: true,
        header: {},
        body: {
          error: {
            param: 'max_completion_tokens',
            code: 'unsupported_parameter',
            message: "Unknown parameter 'max_completion_tokens'",
          },
        },
        bodyText: '',
      });
      await testPromise;
    });

    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(1);
    expect(mocks.setDraftKeyTestStatus).not.toHaveBeenCalled();
    expect(mocks.setTestStatus).not.toHaveBeenCalled();
    expect(mocks.setTestMessage).not.toHaveBeenCalled();
    expect(mocks.showNotification).not.toHaveBeenCalled();
  });

  it('aborts fallback request and suppresses stale status updates when the route edit target changes', async () => {
    const contextA = buildContext([{ apiKey: 'key-provider-0' }]);
    contextA.editIndex = 0;
    contextA.form.modelEntries = [{ name: 'gpt-6.1-sol', alias: '' }];
    contextA.availableModels = ['gpt-6.1-sol'];
    contextA.testModel = 'gpt-6.1-sol';
    mocks.context = contextA;

    const deferred = createDeferred<{
      statusCode: number;
      hasStatusCode: boolean;
      header: Record<string, string[]>;
      body: unknown;
      bodyText: string;
    }>();
    mocks.apiCallRequest.mockReturnValueOnce(deferred.promise);

    const renderer = renderPage();
    let testAllPromise!: Promise<unknown>;
    await act(async () => {
      testAllPromise = Promise.resolve(findTestAllButton(renderer)?.props.onClick());
      await Promise.resolve();
    });

    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(1);
    expect(mocks.setTestStatus).toHaveBeenCalledWith('loading');
    expect(mocks.setDraftKeyTestStatus).toHaveBeenCalledWith(0, { status: 'loading', message: '' });

    mocks.resetDraftKeyTestStatuses.mockClear();
    mocks.setDraftKeyTestStatus.mockClear();
    mocks.setTestStatus.mockClear();
    mocks.setTestMessage.mockClear();
    mocks.showNotification.mockClear();

    const contextB = buildContext([{ apiKey: 'key-provider-1' }]);
    contextB.editIndex = 1;
    contextB.form.modelEntries = [{ name: 'gpt-6.1-sol', alias: '' }];
    contextB.availableModels = ['gpt-6.1-sol'];
    contextB.testModel = 'gpt-6.1-sol';
    mocks.context = contextB;
    act(() => {
      renderer.update(createElement(AiProvidersOpenAIEditPage));
    });

    expect(mocks.resetDraftKeyTestStatuses).toHaveBeenCalledWith(1);
    expect(mocks.setTestStatus).toHaveBeenCalledWith('idle');
    expect(mocks.setTestMessage).toHaveBeenCalledWith('');

    mocks.resetDraftKeyTestStatuses.mockClear();
    mocks.setDraftKeyTestStatus.mockClear();
    mocks.setTestStatus.mockClear();
    mocks.setTestMessage.mockClear();
    mocks.showNotification.mockClear();

    await act(async () => {
      deferred.resolve({
        statusCode: 422,
        hasStatusCode: true,
        header: {},
        body: {
          error: {
            param: 'max_completion_tokens',
            code: 'unsupported_parameter',
            message: 'max_completion_tokens is not supported',
          },
        },
        bodyText: '',
      });
      await testAllPromise;
    });

    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(1);
    expect(mocks.setDraftKeyTestStatus).not.toHaveBeenCalled();
    expect(mocks.setTestStatus).not.toHaveBeenCalled();
    expect(mocks.setTestMessage).not.toHaveBeenCalled();
    expect(mocks.showNotification).not.toHaveBeenCalled();
    expect(findSingleTestButton(renderer)?.props.disabled).not.toBe(true);
    act(() => renderer.unmount());
  });

  it('aborts fallback request and suppresses stale status updates when the CPA connection changes', async () => {
    mocks.authState = {
      apiBase: 'http://cpa-a.local:8317',
      managementKey: 'key-a',
      connectionStatus: 'connected',
    };
    const context = buildContext([{ apiKey: 'test-key' }]);
    context.form.modelEntries = [{ name: 'gpt-6.1-sol', alias: '' }];
    context.availableModels = ['gpt-6.1-sol'];
    context.testModel = 'gpt-6.1-sol';
    mocks.context = context;

    const deferred = createDeferred<{
      statusCode: number;
      hasStatusCode: boolean;
      header: Record<string, string[]>;
      body: unknown;
      bodyText: string;
    }>();
    mocks.apiCallRequest.mockReturnValueOnce(deferred.promise);

    const renderer = renderPage();
    let testAllPromise!: Promise<unknown>;
    await act(async () => {
      testAllPromise = Promise.resolve(findTestAllButton(renderer)?.props.onClick());
      await Promise.resolve();
    });

    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(1);
    expect(mocks.apiCallRequest.mock.calls[0][1]).toEqual({
      baseURL: 'http://cpa-a.local:8317/v0/management',
      headers: { Authorization: 'Bearer key-a' },
      cpampScopedRequest: true,
      timeout: 30_000,
    });

    mocks.resetDraftKeyTestStatuses.mockClear();
    mocks.setDraftKeyTestStatus.mockClear();
    mocks.setTestStatus.mockClear();
    mocks.setTestMessage.mockClear();
    mocks.showNotification.mockClear();

    mocks.authState = {
      apiBase: 'http://cpa-b.local:8317',
      managementKey: 'key-b',
      connectionStatus: 'connected',
    };
    act(() => {
      renderer.update(createElement(AiProvidersOpenAIEditPage));
    });

    expect(mocks.resetDraftKeyTestStatuses).toHaveBeenCalledWith(1);
    expect(mocks.setTestStatus).toHaveBeenCalledWith('idle');
    expect(mocks.setTestMessage).toHaveBeenCalledWith('');

    mocks.resetDraftKeyTestStatuses.mockClear();
    mocks.setDraftKeyTestStatus.mockClear();
    mocks.setTestStatus.mockClear();
    mocks.setTestMessage.mockClear();
    mocks.showNotification.mockClear();

    await act(async () => {
      deferred.resolve({
        statusCode: 400,
        hasStatusCode: true,
        header: {},
        body: {
          error: {
            param: 'max_completion_tokens',
            code: 'unsupported_parameter',
            message: "Unknown parameter 'max_completion_tokens'",
          },
        },
        bodyText: '',
      });
      await testAllPromise;
    });

    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(1);
    expect(mocks.setDraftKeyTestStatus).not.toHaveBeenCalled();
    expect(mocks.setTestStatus).not.toHaveBeenCalled();
    expect(mocks.setTestMessage).not.toHaveBeenCalled();
    expect(mocks.showNotification).not.toHaveBeenCalled();
    expect(findSingleTestButton(renderer)?.props.disabled).not.toBe(true);
    act(() => renderer.unmount());
  });

  it('preserves persisted keyed authIndex token placeholder and custom Authorization headers across both retry attempts', async () => {
    const persistedContext = buildContext([
      { apiKey: 'sk-persisted-secret', authIndex: 'persisted-auth-1', proxyUrl: 'http://proxy:8080' },
    ]);
    persistedContext.form.headers = [{ key: 'X-Trace', value: 'trace-1' }];
    persistedContext.form.modelEntries = [{ name: 'gpt-6.1-sol', alias: '' }];
    persistedContext.availableModels = ['gpt-6.1-sol'];
    persistedContext.testModel = 'gpt-6.1-sol';
    mocks.context = persistedContext;

    mocks.apiCallRequest
      .mockResolvedValueOnce({
        statusCode: 400,
        hasStatusCode: true,
        header: {},
        body: {
          error: {
            param: 'max_completion_tokens',
            code: 'unsupported_parameter',
            message: "Unknown parameter 'max_completion_tokens'",
          },
        },
        bodyText: '',
      })
      .mockResolvedValueOnce({
        statusCode: 200,
        hasStatusCode: true,
        header: {},
        body: {},
        bodyText: '{}',
      });

    const renderer = renderPage();
    await act(async () => {
      await findSingleTestButton(renderer)?.props.onClick();
    });

    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(2);
    for (const [payload] of mocks.apiCallRequest.mock.calls) {
      expect(payload).toMatchObject({
        authIndex: 'persisted-auth-1',
        proxyUrl: 'http://proxy:8080',
        header: {
          'Content-Type': 'application/json',
          'X-Trace': 'trace-1',
          Authorization: 'Bearer $TOKEN$',
        },
      });
    }
    expect(JSON.parse(mocks.apiCallRequest.mock.calls[0][0].data)).toMatchObject({
      model: 'gpt-6.1-sol',
      max_completion_tokens: 128,
    });
    expect(JSON.parse(mocks.apiCallRequest.mock.calls[1][0].data)).toMatchObject({
      model: 'gpt-6.1-sol',
      max_tokens: 5,
    });
    act(() => renderer.unmount());

    mocks.apiCallRequest.mockClear();
    const customAuthContext = buildContext([
      { apiKey: 'sk-persisted-secret', authIndex: 'persisted-auth-2' },
    ]);
    customAuthContext.form.headers = [
      { key: 'Authorization', value: 'Bearer custom-override' },
      { key: 'X-Org', value: 'org-9' },
    ];
    customAuthContext.form.modelEntries = [{ name: 'gpt-4o', alias: '' }];
    customAuthContext.availableModels = ['gpt-4o'];
    customAuthContext.testModel = 'gpt-4o';
    mocks.context = customAuthContext;

    mocks.apiCallRequest
      .mockResolvedValueOnce({
        statusCode: 422,
        hasStatusCode: true,
        header: {},
        body: {
          error: {
            param: 'max_tokens',
            code: 'unsupported_parameter',
            message: 'max_tokens is not supported',
          },
        },
        bodyText: '',
      })
      .mockResolvedValueOnce({
        statusCode: 200,
        hasStatusCode: true,
        header: {},
        body: {},
        bodyText: '{}',
      });

    const customRenderer = renderPage();
    await act(async () => {
      await findSingleTestButton(customRenderer)?.props.onClick();
    });

    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(2);
    for (const [payload] of mocks.apiCallRequest.mock.calls) {
      expect(payload).toMatchObject({
        authIndex: 'persisted-auth-2',
        header: {
          'Content-Type': 'application/json',
          Authorization: 'Bearer custom-override',
          'X-Org': 'org-9',
        },
      });
    }
    expect(JSON.parse(mocks.apiCallRequest.mock.calls[0][0].data)).toMatchObject({
      model: 'gpt-4o',
      max_tokens: 5,
    });
    expect(JSON.parse(mocks.apiCallRequest.mock.calls[1][0].data)).toMatchObject({
      model: 'gpt-4o',
      max_completion_tokens: 128,
    });
    act(() => customRenderer.unmount());
  });

  it('discards stale in-flight single-key test result when row 0 is deleted before response settles', async () => {
    const context = buildContext([
      { apiKey: 'sk-first', proxyUrl: 'http://p1:8080' },
      { apiKey: 'sk-second', proxyUrl: 'http://p2:8080' },
    ]);
    context.form.modelEntries = [{ name: 'gpt-4o', alias: '' }];
    context.availableModels = ['gpt-4o'];
    context.testModel = 'gpt-4o';
    mocks.context = context;

    let resolveRequest!: (value: unknown) => void;
    mocks.apiCallRequest.mockImplementation(
      () =>
        new Promise((resolve) => {
          resolveRequest = resolve;
        })
    );

    const renderer = renderPage();
    const deleteButtons = renderer.root
      .findAllByType('button')
      .filter((btn) => String(btn.props['aria-label'] ?? '').includes('common.delete'));
    const singleTestButtons = renderer.root
      .findAllByType('button')
      .filter((btn) => btn.children.join('').includes('ai_providers.openai_test_single_action'));
    expect(singleTestButtons).toHaveLength(2);
    expect(deleteButtons).toHaveLength(2);

    // 发起第 1 行在途测活
    let inflightPromise!: Promise<void>;
    act(() => {
      inflightPromise = Promise.resolve(singleTestButtons[0].props.onClick());
    });

    // 在响应返回前删除第 1 行，使原第 2 行前移至下标 0
    act(() => {
      deleteButtons[0].props.onClick();
    });
    const setFormCalls = mocks.setForm.mock.calls;
    const lastSetFormUpdater = setFormCalls[setFormCalls.length - 1]?.[0];
    expect(typeof lastSetFormUpdater).toBe('function');
    context.form = lastSetFormUpdater(context.form);
    act(() => {
      renderer.update(<AiProvidersOpenAIEditPage />);
    });

    mocks.setDraftKeyTestStatus.mockClear();

    // 在途测活响应此时才返回：必须被作废，不得污染前移后的新第 1 行
    await act(async () => {
      resolveRequest({
        statusCode: 200,
        hasStatusCode: true,
        header: {},
        body: {},
        bodyText: '{}',
      });
      await inflightPromise;
    });

    expect(mocks.setDraftKeyTestStatus).not.toHaveBeenCalled();
    act(() => renderer.unmount());
  });

  it('shows 4-state subscription session header notice on OpenAI standalone edit page (including mixed-case per-key overrides)', () => {
    const context = buildContext([
      { apiKey: 'sk-1' },
      { apiKey: 'sk-2', headers: { 'X-OPENCODE-SESSION': '$CPA-SESSION-ID' } },
    ]);
    context.form.baseUrl = 'https://opencode.ai/inference/go/openai/v1';
    context.supportsKeyHeaders = true;
    context.supportsSubscriptionSessionHeaders = true;
    mocks.context = context;

    // Dynamic per-key override on Key #2
    const renderer = renderPage();
    expect(
      renderer.root.findByProps({ 'data-subscription-header-state': 'dynamic' }).props[
        'data-subscription-header-name'
      ]
    ).toBe('x-opencode-session');
    act(() => renderer.unmount());

    // Auto when key headers are empty
    context.form.apiKeyEntries = [{ apiKey: 'sk-1' }];
    context.form.headers = [];
    const autoRenderer = renderPage();
    expect(
      autoRenderer.root.findByProps({ 'data-subscription-header-state': 'auto' }).props[
        'data-subscription-header-name'
      ]
    ).toBe('x-opencode-session');
    act(() => autoRenderer.unmount());

    // Static override
    context.form.headers = [{ key: 'X-OpenCode-Session', value: 'ses_fixed_01' }];
    const staticRenderer = renderPage();
    expect(
      staticRenderer.root.findByProps({ 'data-subscription-header-state': 'static' }).props[
        'data-subscription-header-name'
      ]
    ).toBe('x-opencode-session');
    act(() => staticRenderer.unmount());

    // Invalid explicit value
    context.form.headers = [{ key: 'x-opencode-session', value: 'null' }];
    const invalidRenderer = renderPage();
    expect(
      invalidRenderer.root.findByProps({ 'data-subscription-header-state': 'invalid' }).props[
        'data-subscription-header-name'
      ]
    ).toBe('x-opencode-session');
    act(() => invalidRenderer.unmount());

    // Hidden when capability is inactive
    context.supportsSubscriptionSessionHeaders = false;
    const hiddenRenderer = renderPage();
    expect(
      hiddenRenderer.root.findAllByProps({ 'data-testid': 'subscription-session-header-notice' })
    ).toHaveLength(0);
    act(() => hiddenRenderer.unmount());
  });

  it('reuses identical probeId and deterministic x-opencode-session across OpenAI max_completion_tokens -> max_tokens fallback retry', async () => {
    const context = buildContext([{ apiKey: 'sk-oc-1', authIndex: 'auth-oc-1' }]);
    context.form.baseUrl = 'https://opencode.ai/inference/go/openai/v1';
    context.form.headers = [
      { key: 'X-Trace', value: '$CPA-SESSION-ID' },
      { key: 'X-Skip', value: '$X-Inbound-Only' },
    ];
    context.form.modelEntries = [{ name: 'gpt-6.1-sol', alias: '' }];
    context.availableModels = ['gpt-6.1-sol'];
    context.testModel = 'gpt-6.1-sol';
    mocks.context = context;

    mocks.apiCallRequest
      .mockResolvedValueOnce({
        statusCode: 400,
        hasStatusCode: true,
        header: {},
        body: {
          error: {
            param: 'max_completion_tokens',
            code: 'unsupported_parameter',
            message: "Unknown parameter 'max_completion_tokens'",
          },
        },
        bodyText: '',
      })
      .mockResolvedValueOnce({
        statusCode: 200,
        hasStatusCode: true,
        header: {},
        body: {},
        bodyText: '{}',
      });

    const renderer = renderPage();
    await act(async () => {
      await findSingleTestButton(renderer)?.props.onClick();
    });

    expect(mocks.apiCallRequest).toHaveBeenCalledTimes(2);
    const first = mocks.apiCallRequest.mock.calls[0][0];
    const second = mocks.apiCallRequest.mock.calls[1][0];
    expect(first.sessionProbe).toBe(true);
    expect(second.sessionProbe).toBe(true);
    expect(first.probeId).toBeTruthy();
    expect(second.probeId).toBe(first.probeId);
    expect(first.header['x-opencode-session']).toMatch(/^ses_[0-9a-f]{26}$/);
    expect(second.header['x-opencode-session']).toBe(first.header['x-opencode-session']);
    expect(first.header['X-Trace']).toBe(`probe-${first.probeId}`);
    expect(first.header.Authorization).toBe('Bearer $TOKEN$');
    expect(first.header).not.toHaveProperty('X-Skip');
    expect(JSON.stringify(first.header)).not.toContain('$CPA-SESSION-ID');

    act(() => renderer.unmount());
  });
});
