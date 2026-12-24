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
});
