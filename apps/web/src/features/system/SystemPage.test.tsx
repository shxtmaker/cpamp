import { act, create, type ReactTestRenderer } from 'react-test-renderer';
import { MemoryRouter } from 'react-router-dom';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import i18n from '@/i18n';
import { apiKeysApi } from '@/services/api/apiKeys';
import { modelsApi } from '@/services/api/models';
import { useAuthStore, useConfigStore, useModelsStore, useNotificationStore } from '@/stores';
import { SystemPage } from './SystemPage';
import { memoryStorage } from './cpaUpdateTestFixtures';

const availabilityMock = vi.hoisted(() => ({
  managerServiceAvailable: false,
  managerServiceBase: '',
}));

vi.mock('@/hooks/usePanelFeatureAvailability', () => ({
  usePanelFeatureAvailability: () => availabilityMock,
}));

vi.mock('./ManagerUpdates', () => ({
  useManagerUpdates: () => ({ available: false }),
}));

describe('SystemPage upstream model sync isolation and read-back handling (S01 / S02)', () => {
  let renderer: ReactTestRenderer | undefined;
  let prevAuth: {
    connectionStatus: ReturnType<typeof useAuthStore.getState>['connectionStatus'];
    apiBase: string;
    sessionMode: ReturnType<typeof useAuthStore.getState>['sessionMode'];
    managementKey: string;
  };
  let prevConfig: ReturnType<typeof useConfigStore.getState>['config'];
  let fetchConfigSpy: ReturnType<typeof vi.spyOn>;

  beforeEach(async () => {
    await i18n.changeLanguage('zh-CN');
    availabilityMock.managerServiceAvailable = false;
    availabilityMock.managerServiceBase = '';
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true);
    vi.stubGlobal('localStorage', memoryStorage());
    vi.stubGlobal('window', {
      setInterval,
      clearInterval,
      location: { hash: '', search: '' },
    });

    prevAuth = {
      connectionStatus: useAuthStore.getState().connectionStatus,
      apiBase: useAuthStore.getState().apiBase,
      sessionMode: useAuthStore.getState().sessionMode,
      managementKey: useAuthStore.getState().managementKey,
    };
    prevConfig = useConfigStore.getState().config;
    fetchConfigSpy = vi
      .spyOn(useConfigStore.getState(), 'fetchConfig')
      .mockResolvedValue({ apiKeys: ['sk-test'] } as never);

    useAuthStore.setState({
      connectionStatus: 'connected',
      apiBase: '/console/api/v2/cpamp',
      sessionMode: 'manager_embedded',
      managementKey: 'admin-secret',
    });
    useConfigStore.setState({ config: { apiKeys: ['sk-test'] } as never });
    useModelsStore.getState().clearCache();
    useNotificationStore.setState({ notifications: [] });
  });

  afterEach(async () => {
    if (renderer) {
      await act(async () => {
        renderer!.unmount();
      });
      renderer = undefined;
    }
    fetchConfigSpy.mockRestore();
    vi.restoreAllMocks();
    useNotificationStore.setState({ notifications: [] });
    useModelsStore.getState().clearCache();
    useConfigStore.setState({ config: prevConfig });
    useAuthStore.setState(prevAuth);
    vi.unstubAllGlobals();
  });

  async function mountPage() {
    await act(async () => {
      renderer = create(
        <MemoryRouter>
          <SystemPage />
        </MemoryRouter>
      );
      await Promise.resolve();
      await Promise.resolve();
    });
  }

  it('S01: discards delayed sync POST from connection A after switching to B', async () => {
    let finishA!: () => void;
    const waitA = new Promise<void>((resolve) => {
      finishA = resolve;
    });
    const refreshUpstreamSpy = vi
      .spyOn(modelsApi, 'refreshUpstreamModels')
      .mockImplementationOnce(async () => {
        await waitA;
        return { status: 'ok' };
      });
    const fetchModelsSpy = vi
      .spyOn(modelsApi, 'fetchModels')
      .mockResolvedValueOnce([{ name: 'A-initial' }]);

    await mountPage();
    expect(useModelsStore.getState().models.map((m) => m.name)).toEqual(['A-initial']);

    const syncBtn = renderer!.root.findByProps({ 'data-testid': 'system-models-sync-btn' });
    await act(async () => {
      void syncBtn.props.onClick();
    });
    expect(refreshUpstreamSpy).toHaveBeenCalledTimes(1);

    // Switch connection A -> B (SystemPage remounts under new key) and load B's models.
    fetchModelsSpy
      .mockReset()
      .mockResolvedValueOnce([{ name: 'B-model' }])
      .mockResolvedValueOnce([{ name: 'A-stale-model' }]);

    await act(async () => {
      useAuthStore.setState({ apiBase: '/b/api/v2/cpamp', managementKey: 'new-key' });
      useModelsStore.getState().clearCache();
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(useModelsStore.getState().models.map((m) => m.name)).toEqual(['B-model']);
    const callsAfterB = fetchModelsSpy.mock.calls.length;
    useNotificationStore.setState({ notifications: [] });

    // Release delayed A POST: must not fetch A's models, overwrite B, or emit toast.
    await act(async () => {
      finishA();
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(fetchModelsSpy).toHaveBeenCalledTimes(callsAfterB);
    expect(useModelsStore.getState().models.map((m) => m.name)).toEqual(['B-model']);
    expect(useNotificationStore.getState().notifications).toEqual([]);

    // Delayed POST failure from B after switching to C must also emit zero notifications.
    let rejectB!: (err: Error) => void;
    const waitB = new Promise<void>((_, reject) => {
      rejectB = reject;
    });
    refreshUpstreamSpy.mockImplementationOnce(async () => {
      await waitB;
      return { status: 'ok' };
    });
    await act(async () => {
      void renderer!.root.findByProps({ 'data-testid': 'system-models-sync-btn' }).props.onClick();
    });
    fetchModelsSpy.mockReset().mockResolvedValueOnce([{ name: 'C-model' }]);
    await act(async () => {
      useAuthStore.setState({ apiBase: '/c/api/v2/cpamp', managementKey: 'key-c' });
      await Promise.resolve();
      await Promise.resolve();
    });
    useNotificationStore.setState({ notifications: [] });
    await act(async () => {
      rejectB(new Error('stale B error'));
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(useModelsStore.getState().models.map((m) => m.name)).toEqual(['C-model']);
    expect(useNotificationStore.getState().notifications).toEqual([]);
  });

  it('S01: discards delayed first A sync POST across A -> B -> A connection switches', async () => {
    let resolveA1!: () => void;
    const waitA1 = new Promise<void>((resolve) => {
      resolveA1 = resolve;
    });
    const refreshUpstreamSpy = vi
      .spyOn(modelsApi, 'refreshUpstreamModels')
      .mockImplementationOnce(async () => {
        await waitA1;
        return { status: 'ok' };
      });
    const fetchModelsSpy = vi
      .spyOn(modelsApi, 'fetchModels')
      .mockResolvedValueOnce([{ name: 'A-old' }])
      .mockResolvedValueOnce([{ name: 'B-model' }])
      .mockResolvedValueOnce([{ name: 'A-fresh' }])
      .mockResolvedValueOnce([{ name: 'A-stale-from-first' }]);

    await mountPage();
    expect(useModelsStore.getState().models.map((m) => m.name)).toEqual(['A-old']);

    const syncBtn = renderer!.root.findByProps({ 'data-testid': 'system-models-sync-btn' });
    await act(async () => {
      void syncBtn.props.onClick();
    });
    expect(refreshUpstreamSpy).toHaveBeenCalledTimes(1);

    // Switch A -> B -> A.
    await act(async () => {
      useAuthStore.setState({ apiBase: '/b/api/v2/cpamp', managementKey: 'key-b' });
      await Promise.resolve();
      await Promise.resolve();
    });
    await act(async () => {
      useAuthStore.setState({ apiBase: '/console/api/v2/cpamp', managementKey: 'admin-secret' });
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(useModelsStore.getState().models.map((m) => m.name)).toEqual(['A-fresh']);
    const callsBeforeSettle = fetchModelsSpy.mock.calls.length;
    useNotificationStore.setState({ notifications: [] });

    await act(async () => {
      resolveA1();
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(fetchModelsSpy).toHaveBeenCalledTimes(callsBeforeSettle);
    expect(useModelsStore.getState().models.map((m) => m.name)).toEqual(['A-fresh']);
    expect(useNotificationStore.getState().notifications).toEqual([]);
  });

  it('S02: retains 12 stale models on read-back 503, exposes reload-only retry, and reports 0 on empty ok', async () => {
    const initialTwelve = Array.from({ length: 12 }, (_, idx) => ({ name: `model-${idx + 1}` }));
    const err503 = Object.assign(new Error('Service Unavailable'), { status: 503 });
    const refreshUpstreamSpy = vi
      .spyOn(modelsApi, 'refreshUpstreamModels')
      .mockResolvedValue({ status: 'ok' });
    const fetchModelsSpy = vi
      .spyOn(modelsApi, 'fetchModels')
      .mockResolvedValueOnce(initialTwelve)
      .mockRejectedValueOnce(err503)
      .mockResolvedValueOnce([{ name: 'reloaded-1' }, { name: 'reloaded-2' }])
      .mockResolvedValueOnce([]);
    vi.spyOn(apiKeysApi, 'list').mockResolvedValue([]);

    await mountPage();
    expect(useModelsStore.getState().models).toHaveLength(12);

    // POST succeeds, GET returns 503: keep 12 models, do NOT show success toast.
    useNotificationStore.setState({ notifications: [] });
    const syncBtn = renderer!.root.findByProps({ 'data-testid': 'system-models-sync-btn' });
    await act(async () => {
      await syncBtn.props.onClick();
    });
    expect(refreshUpstreamSpy).toHaveBeenCalledTimes(1);
    expect(fetchModelsSpy).toHaveBeenCalledTimes(2);
    expect(useModelsStore.getState().models).toHaveLength(12);
    const notesAfterFail = useNotificationStore.getState().notifications;
    expect(notesAfterFail.some((n) => n.type === 'success')).toBe(false);
    expect(notesAfterFail.some((n) => n.type === 'warning')).toBe(true);
    expect(
      renderer!.root.findByProps({ 'data-testid': 'system-models-sync-readback-warning' })
    ).toBeTruthy();

    // Retry reload list only: must NOT re-POST refreshUpstreamModels.
    useNotificationStore.setState({ notifications: [] });
    const retryBtn = renderer!.root.findByProps({
      'data-testid': 'system-models-retry-reload-btn',
    });
    await act(async () => {
      await retryBtn.props.onClick();
    });
    expect(refreshUpstreamSpy).toHaveBeenCalledTimes(1);
    expect(fetchModelsSpy).toHaveBeenCalledTimes(3);
    expect(useModelsStore.getState().models).toHaveLength(2);
    expect(
      renderer!.root.findAllByProps({ 'data-testid': 'system-models-sync-readback-warning' })
    ).toHaveLength(0);
    expect(useNotificationStore.getState().notifications).toEqual(
      expect.arrayContaining([
        expect.objectContaining({
          type: 'success',
          message: i18n.t('system_info.models_sync_upstream_success', {
            lng: 'zh-CN',
            count: 2,
          }),
        }),
      ])
    );

    // Sync succeeding with empty [] read-back reports 0 models.
    useNotificationStore.setState({ notifications: [] });
    await act(async () => {
      await syncBtn.props.onClick();
    });
    expect(refreshUpstreamSpy).toHaveBeenCalledTimes(2);
    expect(fetchModelsSpy).toHaveBeenCalledTimes(4);
    expect(useModelsStore.getState().models).toEqual([]);
    expect(useNotificationStore.getState().notifications).toEqual(
      expect.arrayContaining([
        expect.objectContaining({
          type: 'success',
          message: i18n.t('system_info.models_sync_upstream_success', {
            lng: 'zh-CN',
            count: 0,
          }),
        }),
      ])
    );
  });
});
