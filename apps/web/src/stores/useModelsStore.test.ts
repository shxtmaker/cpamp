import { beforeEach, describe, expect, it, vi } from 'vitest';
import { modelsApi } from '@/services/api/models';
import type { ModelInfo } from '@/utils/models';
import { buildModelsConnectionScopeKey, useModelsStore } from './useModelsStore';

vi.mock('@/services/api/models', () => ({
  modelsApi: {
    fetchModels: vi.fn(),
  },
}));

describe('useModelsStore', () => {
  beforeEach(() => {
    useModelsStore.getState().clearCache();
    vi.mocked(modelsApi.fetchModels).mockReset();
    vi.mocked(modelsApi.fetchModels).mockResolvedValue([{ name: 'gpt-test' }]);
  });

  it('passes the Fresh admin credential to the embedded model bridge and scopes its cache', async () => {
    const store = useModelsStore.getState();

    await store.fetchModels('/console/api/v2/cpamp', undefined, false, 'admin-one');
    expect(modelsApi.fetchModels).toHaveBeenCalledWith('/console/api/v2/cpamp', undefined, {
      Authorization: 'Bearer admin-one',
    });

    await useModelsStore
      .getState()
      .fetchModels('/console/api/v2/cpamp', undefined, false, 'admin-one');
    expect(modelsApi.fetchModels).toHaveBeenCalledTimes(1);

    await useModelsStore
      .getState()
      .fetchModels('/console/api/v2/cpamp', undefined, false, 'admin-two');
    expect(modelsApi.fetchModels).toHaveBeenCalledTimes(2);
  });
});

describe('model list revalidation', () => {
  beforeEach(() => {
    useModelsStore.getState().clearCache();
    vi.mocked(modelsApi.fetchModels).mockReset();
  });

  const deferred = () => {
    let resolve!: (value: ModelInfo[]) => void;
    let reject!: (reason: unknown) => void;
    const promise = new Promise<ModelInfo[]>((yes, no) => {
      resolve = yes;
      reject = no;
    });
    return { promise, resolve, reject };
  };

  it('retains the last successful list during pending and failed refreshes', async () => {
    vi.mocked(modelsApi.fetchModels).mockResolvedValueOnce([{ name: 'old' }]);
    await useModelsStore.getState().fetchModels('a', 'key');
    const next = deferred();
    vi.mocked(modelsApi.fetchModels).mockReturnValueOnce(next.promise);
    const pending = useModelsStore.getState().fetchModels('a', 'key', true);
    expect(useModelsStore.getState().models).toEqual([{ name: 'old' }]);
    next.reject(new Error('offline'));
    await expect(pending).rejects.toThrow('offline');
    expect(useModelsStore.getState().models).toEqual([{ name: 'old' }]);
    expect(useModelsStore.getState().error).toBe('offline');
  });

  it('clears old scope data immediately and ignores its late response', async () => {
    const old = deferred();
    const next = deferred();
    vi.mocked(modelsApi.fetchModels)
      .mockResolvedValueOnce([{ name: 'initial' }])
      .mockReturnValueOnce(old.promise)
      .mockReturnValueOnce(next.promise);
    await useModelsStore.getState().fetchModels('a', 'key');
    const first = useModelsStore.getState().fetchModels('a', 'key', true);
    const second = useModelsStore.getState().fetchModels('b', 'new-key', true);
    expect(useModelsStore.getState().models).toEqual([]);
    next.resolve([{ name: 'new-scope' }]);
    await second;
    old.resolve([{ name: 'stale' }]);
    await first;
    expect(useModelsStore.getState().models).toEqual([{ name: 'new-scope' }]);
  });

  it('does not restore data after an explicit cache invalidation', async () => {
    const old = deferred();
    vi.mocked(modelsApi.fetchModels).mockReturnValueOnce(old.promise);
    const pending = useModelsStore.getState().fetchModels('a');
    useModelsStore.getState().clearCache();
    old.resolve([{ name: 'invalidated' }]);
    await pending;
    expect(useModelsStore.getState().models).toEqual([]);
    expect(useModelsStore.getState().loading).toBe(false);
  });

  it('finishes busy state when a cache read supersedes an in-flight refresh', async () => {
    vi.mocked(modelsApi.fetchModels).mockResolvedValueOnce([{ name: 'cached' }]);
    await useModelsStore.getState().fetchModels('a');
    const old = deferred();
    vi.mocked(modelsApi.fetchModels).mockReturnValueOnce(old.promise);
    const pending = useModelsStore.getState().fetchModels('a', undefined, true);
    await useModelsStore.getState().fetchModels('a');
    expect(useModelsStore.getState().loading).toBe(false);
    old.resolve([{ name: 'superseded' }]);
    await pending;
    expect(useModelsStore.getState().models).toEqual([{ name: 'cached' }]);
  });

  it('increments monotonic connectionEpoch across A -> B -> A and aborts stale guarded fetches', async () => {
    const epochA1 = useModelsStore.getState().syncConnectionScope('/a/api/v2/cpamp', 'key-a');
    const scopeA = buildModelsConnectionScopeKey('/a/api/v2/cpamp', 'key-a');
    const epochB = useModelsStore.getState().syncConnectionScope('/b/api/v2/cpamp', 'key-b');
    const epochA2 = useModelsStore.getState().syncConnectionScope('/a/api/v2/cpamp', 'key-a');

    expect(epochB).toBeGreaterThan(epochA1);
    expect(epochA2).toBeGreaterThan(epochB);

    // A stale caller holding epochA1 is rejected before dispatch even after returning to scope A.
    const abortedBeforeDispatch = await useModelsStore
      .getState()
      .fetchModelsWithResult('/a/api/v2/cpamp', undefined, true, 'key-a', {
        expectedConnectionEpoch: epochA1,
        expectedScopeKey: scopeA,
      });
    expect(abortedBeforeDispatch).toEqual({ status: 'stale_aborted' });
    expect(modelsApi.fetchModels).not.toHaveBeenCalled();

    // A guarded in-flight request aborted mid-flight by scope switch never writes data or error.
    const slowA = deferred();
    vi.mocked(modelsApi.fetchModels).mockReturnValueOnce(slowA.promise);
    const pendingA = useModelsStore
      .getState()
      .fetchModelsWithResult('/a/api/v2/cpamp', undefined, true, 'key-a', {
        expectedConnectionEpoch: epochA2,
        expectedScopeKey: scopeA,
      });

    useModelsStore.getState().syncConnectionScope('/b/api/v2/cpamp', 'key-b');
    vi.mocked(modelsApi.fetchModels).mockResolvedValueOnce([{ name: 'B-model' }]);
    const bResult = await useModelsStore
      .getState()
      .fetchModelsWithResult('/b/api/v2/cpamp', undefined, true, 'key-b');
    expect(bResult).toEqual({ status: 'ok', models: [{ name: 'B-model' }] });

    slowA.resolve([{ name: 'A-stale' }]);
    await expect(pendingA).resolves.toEqual({ status: 'stale_aborted' });
    expect(useModelsStore.getState().models).toEqual([{ name: 'B-model' }]);
    expect(useModelsStore.getState().error).toBeNull();
  });

  it('distinguishes ok empty snapshots from error and stale_aborted in fetchModelsWithResult', async () => {
    const epoch = useModelsStore.getState().syncConnectionScope('/a/api/v2/cpamp', 'key-a');
    const scope = buildModelsConnectionScopeKey('/a/api/v2/cpamp', 'key-a');

    vi.mocked(modelsApi.fetchModels).mockResolvedValueOnce([{ name: 'existing-1' }]);
    const initial = await useModelsStore
      .getState()
      .fetchModelsWithResult('/a/api/v2/cpamp', undefined, true, 'key-a', {
        expectedConnectionEpoch: epoch,
        expectedScopeKey: scope,
      });
    expect(initial).toEqual({ status: 'ok', models: [{ name: 'existing-1' }] });

    // Read-back 503 retains existing snapshot and returns structured error.
    const err503 = Object.assign(new Error('Service Unavailable'), { status: 503 });
    vi.mocked(modelsApi.fetchModels).mockRejectedValueOnce(err503);
    const failed = await useModelsStore
      .getState()
      .fetchModelsWithResult('/a/api/v2/cpamp', undefined, true, 'key-a', {
        expectedConnectionEpoch: epoch,
        expectedScopeKey: scope,
      });
    expect(failed).toEqual({ status: 'error', error: err503 });
    expect(useModelsStore.getState().models).toEqual([{ name: 'existing-1' }]);

    // Valid empty array replaces snapshot with 0 items and returns ok.
    vi.mocked(modelsApi.fetchModels).mockResolvedValueOnce([]);
    const emptyRes = await useModelsStore
      .getState()
      .fetchModelsWithResult('/a/api/v2/cpamp', undefined, true, 'key-a', {
        expectedConnectionEpoch: epoch,
        expectedScopeKey: scope,
      });
    expect(emptyRes).toEqual({ status: 'ok', models: [] });
    expect(useModelsStore.getState().models).toEqual([]);
  });
});
