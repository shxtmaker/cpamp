import axios from 'axios';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  CLIENT_SESSION_HEADER,
  extensionsApi,
  getClientSessionId,
  resetClientSessionIdForTests,
  resolveExtensionsBaseUrl,
} from './extensions';

describe('extensionsApi', () => {
  beforeEach(() => {
    vi.restoreAllMocks();
    resetClientSessionIdForTests();
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('resolves /api/v2/extensions from Full Web cpamp base and standalone base URLs', () => {
    expect(resolveExtensionsBaseUrl('https://host.example/abc123/api/v2/cpamp')).toBe(
      'https://host.example/abc123/api/v2/extensions'
    );
    expect(resolveExtensionsBaseUrl('https://host.example/abc123/api/v2/')).toBe(
      'https://host.example/abc123/api/v2/extensions'
    );
    expect(resolveExtensionsBaseUrl('http://localhost:18317')).toBe(
      'http://localhost:18317/api/v2/extensions'
    );
  });

  it('generates and reuses a per-tab X-CPAMP-Client-Session header', async () => {
    const getSpy = vi.spyOn(axios, 'get').mockResolvedValueOnce({
      data: {
        status: 'ok',
        supported: true,
        writable: true,
        capabilities: ['group_routing_v1', 'quota_read_v1', 'key_headers_v1'],
      },
    });

    const sessionId = getClientSessionId();
    expect(sessionId.length).toBeGreaterThan(8);
    expect(getClientSessionId()).toBe(sessionId);

    const caps = await extensionsApi.getCapabilities(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret'
    );
    expect(caps.supported).toBe(true);
    expect(caps.capabilities).toEqual(['group_routing_v1', 'quota_read_v1', 'key_headers_v1']);
    expect(getSpy).toHaveBeenCalledWith(
      'https://panel.example/secret/api/v2/extensions/capabilities',
      expect.objectContaining({
        headers: expect.objectContaining({
          Authorization: 'Bearer admin-secret',
          [CLIENT_SESSION_HEADER]: sessionId,
        }),
      })
    );
  });

  it('gracefully degrades 404 capabilities to unsupported instead of throwing', async () => {
    vi.spyOn(axios, 'get').mockRejectedValueOnce({
      isAxiosError: true,
      message: 'Not Found',
      response: { status: 404, data: { error: 'not_found' } },
    });

    const caps = await extensionsApi.getCapabilities(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret'
    );
    expect(caps.supported).toBe(false);
    expect(caps.writable).toBe(false);
    expect(caps.capabilities).toEqual([]);
    expect(caps.status).toBe('unsupported');
  });

  it('gracefully degrades 501 capabilities to unsupported and rejects malformed 200 payloads', async () => {
    vi.spyOn(axios, 'get').mockRejectedValueOnce({
      isAxiosError: true,
      message: 'Not Implemented',
      response: { status: 501, data: { error: 'not_implemented' } },
    });

    const unsupported = await extensionsApi.getCapabilities(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret'
    );
    expect(unsupported.status).toBe('unsupported');
    expect(unsupported.supported).toBe(false);

    vi.spyOn(axios, 'get').mockResolvedValueOnce({
      data: '<html>502 Bad Gateway</html>',
    });
    await expect(
      extensionsApi.getCapabilities('https://panel.example/secret/api/v2/cpamp', 'admin-secret')
    ).rejects.toMatchObject({ code: 'malformed_capabilities_response' });

    vi.spyOn(axios, 'get').mockResolvedValueOnce({
      data: { status: 'ok', supported: true, capabilities: 'not-an-array' },
    });
    await expect(
      extensionsApi.getCapabilities('https://panel.example/secret/api/v2/cpamp', 'admin-secret')
    ).rejects.toMatchObject({ code: 'malformed_capabilities_response' });
  });

  it('sends batch quota query in a single POST and handles trial_hold_uninitialized', async () => {
    const postSpy = vi.spyOn(axios, 'post').mockResolvedValueOnce({
      data: {
        status: 'trial_hold_uninitialized',
        items: [],
      },
    });

    const result = await extensionsApi.queryQuotas(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret',
      {
        targets: [
          { target_kind: 'provider', target_id: 'p_1' },
          { target_kind: 'provider', target_id: 'p_2' },
        ],
      }
    );

    expect(postSpy).toHaveBeenCalledTimes(1);
    expect(postSpy).toHaveBeenCalledWith(
      'https://panel.example/secret/api/v2/extensions/quotas/query',
      {
        targets: [
          { target_kind: 'provider', target_id: 'p_1' },
          { target_kind: 'provider', target_id: 'p_2' },
        ],
      },
      expect.objectContaining({
        headers: expect.objectContaining({
          [CLIENT_SESSION_HEADER]: expect.any(String),
        }),
      })
    );
    expect(result.status).toBe('trial_hold_uninitialized');
    expect(result.items).toEqual([]);
  });

  it('attaches strong If-Match header and preview_id when saving group policy', async () => {
    const putSpy = vi.spyOn(axios, 'put').mockResolvedValueOnce({
      data: {
        server_id: 'srv-1',
        applied_rev: 2,
        etag: '"etag-2"',
        'provider-groups': [],
        'group-routing': { enabled: true, 'unbound-policy': 'deny' },
      },
    });

    const saved = await extensionsApi.saveGroupPolicy(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret',
      {
        etag: '"etag-1"',
        expected_applied_rev: 1,
        preview_id: 'prev-123',
        'provider-groups': [],
        'group-routing': { enabled: true, 'unbound-policy': 'deny' },
        provider_bindings: [{ kind: 'provider', static_id: 'p_new_1', name: 'OpenRouter' }],
      }
    );

    expect(saved.applied_rev).toBe(2);
    expect(putSpy).toHaveBeenCalledWith(
      'https://panel.example/secret/api/v2/extensions/routing/group-policy',
      expect.objectContaining({
        preview_id: 'prev-123',
        provider_bindings: [{ kind: 'provider', static_id: 'p_new_1', name: 'OpenRouter' }],
      }),
      expect.objectContaining({
        headers: expect.objectContaining({
          'If-Match': '"etag-1"',
          [CLIENT_SESSION_HEADER]: expect.any(String),
        }),
      })
    );
  });

  it('aligns wire contracts with extquota controller (items/config/secret/item/slots)', async () => {
    vi.spyOn(axios, 'get').mockResolvedValueOnce({
      data: {
        status: 'ok',
        items: [
          {
            target_kind: 'provider',
            target_id: 'p_other',
            source: 'deepseek',
            enabled: false,
            poll_interval_sec: 300,
            auto_action: 'none',
          },
          {
            target_kind: 'provider',
            target_id: 'p_or',
            source: 'openrouter-account',
            enabled: true,
            poll_interval_sec: 120,
            auto_action: 'cooldown',
            has_secret: true,
          },
        ],
      },
    });
    const loaded = await extensionsApi.getQuotaConfig(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret',
      { target_kind: 'provider', target_id: 'p_or' }
    );
    expect(loaded?.source).toBe('openrouter-account');
    expect(loaded?.has_secret).toBe(true);

    const putSpy = vi
      .spyOn(axios, 'put')
      .mockResolvedValueOnce({
        data: {
          status: 'ok',
          secret_ref_id: 'sec_1',
          target_id: 'p_or',
          source: 'openrouter-account',
          has_secret: true,
          secret_updated_at_ms: 1700000000000,
        },
      })
      .mockResolvedValueOnce({
        data: {
          status: 'ok',
          config: {
            target_kind: 'provider',
            target_id: 'p_or',
            source: 'openrouter-account',
            enabled: true,
            poll_interval_sec: 120,
            auto_action: 'cooldown',
            has_secret: true,
            secret_updated_at_ms: 1700000000000,
          },
        },
      });

    const secRes = await extensionsApi.saveQuotaSecret(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret',
      {
        target_id: 'p_or',
        source: 'openrouter-account',
        secret: 'sk-mgmt-secret',
      }
    );
    expect(secRes.secret_ref_id).toBe('sec_1');
    expect(putSpy).toHaveBeenNthCalledWith(
      1,
      'https://panel.example/secret/api/v2/extensions/quotas/secrets',
      {
        target_id: 'p_or',
        source: 'openrouter-account',
        secret: 'sk-mgmt-secret',
      },
      expect.any(Object)
    );

    const cfgRes = await extensionsApi.saveQuotaConfig(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret',
      {
        target_kind: 'provider',
        target_id: 'p_or',
        source: 'openrouter-account',
        enabled: true,
        poll_interval_sec: 120,
        auto_action: 'cooldown',
        secret_ref_id: 'sec_1',
      }
    );
    expect(cfgRes.has_secret).toBe(true);
    expect(cfgRes.poll_interval_sec).toBe(120);

    vi.spyOn(axios, 'post').mockResolvedValueOnce({
      data: {
        status: 'ok',
        item: {
          target_kind: 'provider',
          target_id: 'p_or',
          source: 'openrouter-account',
          status: 'ok',
          stale: false,
          metrics: [],
        },
      },
    });
    const refreshed = await extensionsApi.refreshQuota(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret',
      { target_kind: 'provider', target_id: 'p_or', source: 'openrouter-account' }
    );
    expect(refreshed.target_id).toBe('p_or');
    expect(refreshed.status).toBe('ok');

    vi.spyOn(axios, 'get').mockResolvedValueOnce({
      data: {
        status: 'ok',
        server_id: 'srv-1',
        slots: [
          {
            slot_id: 'slot-1',
            server_id: 'srv-1',
            boot_id: 'boot-1',
            target_kind: 'provider',
            target_id: 'p_or',
            binding_rev: 'rev-1',
            model_scope: '*',
            source: 'openrouter-account',
            reason: 'quota_exhausted',
            constraint_id: 'credits',
            action: 'cooldown',
            writer_epoch: 1,
            revision: 2,
            ttl_seconds: 300,
            remaining_seconds: 280,
            active: true,
            updated_at_ms: 1700000000000,
          },
        ],
      },
    });
    const leases = await extensionsApi.listLeases(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret'
    );
    expect(leases.slots).toHaveLength(1);
    expect(leases.items).toHaveLength(1);
    expect(leases.slots[0]?.slot_id).toBe('slot-1');
  });

  it('F09: getQuotaConfigs returns all rows for a target and saveQuotaConfig forwards replacement fields and surfaces fence_pending', async () => {
    vi.spyOn(axios, 'get').mockResolvedValueOnce({
      data: {
        status: 'ok',
        items: [
          {
            target_kind: 'provider',
            target_id: 'p_other',
            source: 'deepseek',
            scope_key: '__global__',
            enabled: true,
            poll_interval_sec: 60,
            auto_action: 'cooldown',
          },
          {
            target_kind: 'provider',
            target_id: 'p_multi',
            source: 'disabled',
            scope_key: '__global__',
            enabled: false,
            poll_interval_sec: 300,
            auto_action: 'none',
          },
          {
            target_kind: 'provider',
            target_id: 'p_multi',
            source: 'deepseek',
            scope_key: '__global__',
            enabled: true,
            poll_interval_sec: 60,
            auto_action: 'cooldown',
            policy_rev: 4,
          },
          {
            target_kind: 'provider',
            target_id: 'p_multi',
            source: 'moonshot',
            scope_key: 'team-a',
            enabled: true,
            poll_interval_sec: 120,
            auto_action: 'deprioritize',
          },
        ],
      },
    });

    const rows = await extensionsApi.getQuotaConfigs(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret',
      { target_kind: 'provider', target_id: 'p_multi' }
    );
    expect(rows).toHaveLength(3);
    expect(rows.map((r) => `${r.source}:${r.scope_key}`)).toEqual([
      'disabled:__global__',
      'deepseek:__global__',
      'moonshot:team-a',
    ]);

    const putSpy = vi.spyOn(axios, 'put').mockResolvedValueOnce({
      data: {
        status: 'ok',
        config: {
          target_kind: 'provider',
          target_id: 'p_multi',
          source: 'disabled',
          scope_key: '__global__',
          enabled: false,
          poll_interval_sec: 60,
          auto_action: 'none',
        },
        fence_pending: true,
        fence: {
          status: 'pending_reconcile',
          reconcile_status: 'pending_reconcile',
          pending_reconcile: true,
          error_message: 'gateway offline',
        },
        disabled_configs: [
          {
            target_kind: 'provider',
            target_id: 'p_multi',
            source: 'deepseek',
            scope_key: '__global__',
            enabled: false,
            poll_interval_sec: 60,
            auto_action: 'none',
          },
        ],
      },
    });

    const saved = await extensionsApi.saveQuotaConfig(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret',
      {
        target_kind: 'provider',
        target_id: 'p_multi',
        source: 'disabled',
        scope_key: '__global__',
        enabled: false,
        poll_interval_sec: 60,
        auto_action: 'none',
        previous_source: 'deepseek',
        previous_scope_key: '__global__',
      }
    );

    expect(putSpy).toHaveBeenCalledWith(
      'https://panel.example/secret/api/v2/extensions/quotas/config',
      expect.objectContaining({
        source: 'disabled',
        enabled: false,
        auto_action: 'none',
        previous_source: 'deepseek',
        previous_scope_key: '__global__',
      }),
      expect.any(Object)
    );
    expect(saved.fence_pending).toBe(true);
    expect(saved.fence?.pending_reconcile).toBe(true);
    expect(saved.disabled_configs).toHaveLength(1);
    expect(saved.disabled_configs?.[0]?.source).toBe('deepseek');
  });

  it('S07: getQuotaConfigs returns [] on 404/confirmed empty but rethrows 503 and network timeouts', async () => {
    const err404 = Object.assign(new Error('Not Found'), {
      isAxiosError: true,
      response: { status: 404, data: { message: 'not found' } },
    });
    vi.spyOn(axios, 'get').mockRejectedValueOnce(err404);
    await expect(
      extensionsApi.getQuotaConfigs('https://panel.example/secret/api/v2/cpamp', 'admin-secret', {
        target_kind: 'provider',
        target_id: 'p_missing',
      })
    ).resolves.toEqual([]);

    const err503 = Object.assign(new Error('Service Unavailable'), {
      isAxiosError: true,
      response: { status: 503, data: { message: 'backend unavailable' } },
    });
    vi.spyOn(axios, 'get').mockRejectedValueOnce(err503);
    await expect(
      extensionsApi.getQuotaConfigs('https://panel.example/secret/api/v2/cpamp', 'admin-secret', {
        target_kind: 'provider',
        target_id: 'p_err',
      })
    ).rejects.toMatchObject({ status: 503, message: 'backend unavailable' });

    const errTimeout = Object.assign(new Error('timeout of 20000ms exceeded'), {
      isAxiosError: true,
      code: 'ECONNABORTED',
    });
    vi.spyOn(axios, 'get').mockRejectedValueOnce(errTimeout);
    await expect(
      extensionsApi.getQuotaConfigs('https://panel.example/secret/api/v2/cpamp', 'admin-secret', {
        target_kind: 'provider',
        target_id: 'p_timeout',
      })
    ).rejects.toMatchObject({ code: 'ECONNABORTED' });

    const stagedPutSpy = vi.spyOn(axios, 'put').mockResolvedValueOnce({
      data: {
        status: 'ok',
        secret_ref_id: 'sec_staged_abc123',
        target_id: 'p_od',
        source: 'opendesign',
        has_secret: true,
        secret_updated_at_ms: 1700000000000,
      },
    });
    const stagedRes = await extensionsApi.saveQuotaSecret(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret',
      {
        target_id: 'p_od',
        source: 'opendesign',
        secret: 'sid=v2',
        secret_ref_id: 'sec_staged_abc123',
        staged: true,
      }
    );
    expect(stagedPutSpy).toHaveBeenCalledWith(
      'https://panel.example/secret/api/v2/extensions/quotas/secrets',
      {
        target_id: 'p_od',
        source: 'opendesign',
        secret: 'sid=v2',
        secret_ref_id: 'sec_staged_abc123',
        staged: true,
      },
      expect.any(Object)
    );
    expect(stagedRes.secret_ref_id).toBe('sec_staged_abc123');
  });

  it('Stage 5: saveGroupPolicy forwards 5 preconditions + AbortSignal; direct CPA Panel Lite path sends X-CPA-Guard: 1 and 4 CPA native preconditions', async () => {
    const putSpy = vi.spyOn(axios, 'put').mockResolvedValueOnce({
      data: {
        status: 'ok',
        server_id: 'srv-1',
        boot_id: 'boot-1',
        connection_epoch: 4,
        connection_epoch_str: '4',
        applied_rev: 2,
        applied_rev_str: '2',
        etag: '"etag-2"',
        'provider-groups': [],
        'group-routing': { enabled: true, 'unbound-policy': 'default' },
      },
    });
    const controller = new AbortController();

    await extensionsApi.saveGroupPolicy(
      'https://panel.example/secret/api/v2/cpamp',
      'admin-secret',
      {
        etag: '"etag-1"',
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_connection_epoch: '9007199254740993',
        expected_applied_rev: '9007199254740995',
        'provider-groups': [],
        'group-routing': { enabled: true, 'unbound-policy': 'default' },
        provider_bindings: [
          {
            kind: 'key',
            static_id: 'p_codex_1',
            expected_binding_rev: 'rev-codex-1',
          },
        ],
      },
      controller.signal
    );

    expect(putSpy).toHaveBeenCalledWith(
      'https://panel.example/secret/api/v2/extensions/routing/group-policy',
      expect.objectContaining({
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_connection_epoch: '9007199254740993',
        expected_applied_rev: '9007199254740995',
        provider_bindings: [
          {
            kind: 'key',
            static_id: 'p_codex_1',
            expected_binding_rev: 'rev-codex-1',
          },
        ],
      }),
      expect.objectContaining({
        signal: controller.signal,
        headers: expect.objectContaining({
          'If-Match': '"etag-1"',
        }),
      })
    );

    // Direct CPA save rejects weak ETag before hitting network
    await expect(
      extensionsApi.saveDirectCpaGroupPolicy({
        etag: 'W/"weak-etag"',
        expected_server_id: 'srv-1',
        expected_boot_id: 'boot-1',
        expected_applied_rev: 1,
        'provider-groups': [],
        'group-routing': { enabled: true, 'unbound-policy': 'default' },
      })
    ).rejects.toMatchObject({ status: 412, code: 'weak_etag_rejected' });
  });
});
