import { describe, expect, it } from 'vitest';
import { buildHeaderObject, headersToEntries } from '@/utils/headers';
import vectors from './__fixtures__/subscription-session-vectors.json';
import {
  HEADER_COMMANDCODE_SESSION,
  HEADER_OPENCODE_SESSION,
  SUBSCRIPTION_SESSION_HEADERS_CAPABILITY,
  deriveSubscriptionHeaderValue,
  hasSubscriptionSessionHeadersCapability,
  matchSubscriptionBaseUrl,
  matchSubscriptionInferenceEndpoint,
  prepareProviderConnectivityProbe,
  resolveSubscriptionSessionHeaderStatus,
  validateSubscriptionHeaderValue,
} from './subscriptionSessionHeader';

type UrlVector = {
  name: string;
  url: string;
  matched: boolean;
  provider?: string;
  header_name?: string;
};

type HeaderValueVector = {
  name: string;
  input?: string;
  repeat_char?: string;
  repeat_count?: number;
  valid: boolean;
  normalized?: string;
};

describe('subscriptionSessionHeader shared vectors parity (F04)', () => {
  it.each(vectors.base_urls as UrlVector[])(
    'matchSubscriptionBaseUrl: $name',
    ({ url, matched, provider, header_name }) => {
      const result = matchSubscriptionBaseUrl(url);
      if (!matched) {
        expect(result).toBeNull();
        return;
      }
      expect(result).toEqual({
        provider,
        headerName: header_name,
      });
    }
  );

  it.each(vectors.inference_endpoints as UrlVector[])(
    'matchSubscriptionInferenceEndpoint: $name',
    ({ url, matched, provider, header_name }) => {
      const result = matchSubscriptionInferenceEndpoint(url);
      if (!matched) {
        expect(result).toBeNull();
        return;
      }
      expect(result).toEqual({
        provider,
        headerName: header_name,
      });
    }
  );

  it.each(vectors.header_values as HeaderValueVector[])(
    'validateSubscriptionHeaderValue: $name',
    ({ input, repeat_char, repeat_count, valid, normalized }) => {
      const value =
        repeat_char !== undefined && repeat_count !== undefined
          ? repeat_char.repeat(repeat_count)
          : (input ?? '');
      const result = validateSubscriptionHeaderValue(value);
      expect(result.valid).toBe(valid);
      if (valid) {
        expect(result.normalized).toBe(normalized ?? value.trim());
      } else {
        expect(result.normalized).toBe('');
      }
    }
  );

  it('rejects parent-directory traversal above root, backslashes, and missing schemes', () => {
    expect(matchSubscriptionBaseUrl('https://opencode.ai/../inference/go')).toBeNull();
    expect(matchSubscriptionBaseUrl('https://opencode.ai\\inference\\go')).toBeNull();
    expect(matchSubscriptionBaseUrl('opencode.ai/inference/go')).toBeNull();
    expect(
      matchSubscriptionInferenceEndpoint(
        'https://opencode.ai/inference/go/openai/../openai/v1/chat/completions'
      )
    ).toEqual({
      provider: 'opencode',
      headerName: HEADER_OPENCODE_SESSION,
    });
  });
});

describe('hasSubscriptionSessionHeadersCapability', () => {
  it('checks Set, array, and capability response objects', () => {
    expect(hasSubscriptionSessionHeadersCapability(null)).toBe(false);
    expect(hasSubscriptionSessionHeadersCapability(undefined)).toBe(false);
    expect(hasSubscriptionSessionHeadersCapability(new Set(['key_headers_v1']))).toBe(false);
    expect(
      hasSubscriptionSessionHeadersCapability(new Set([SUBSCRIPTION_SESSION_HEADERS_CAPABILITY]))
    ).toBe(true);
    expect(
      hasSubscriptionSessionHeadersCapability({
        capabilities: ['key_headers_v1', SUBSCRIPTION_SESSION_HEADERS_CAPABILITY],
      })
    ).toBe(true);
    expect(hasSubscriptionSessionHeadersCapability([SUBSCRIPTION_SESSION_HEADERS_CAPABILITY])).toBe(
      true
    );
  });
});

describe('resolveSubscriptionSessionHeaderStatus (4-state F08)', () => {
  it('returns null for non-subscription base URLs', () => {
    expect(
      resolveSubscriptionSessionHeaderStatus({
        baseUrl: 'https://api.openai.com/v1',
        providerHeaders: [{ key: HEADER_OPENCODE_SESSION, value: 'null' }],
      })
    ).toBeNull();
  });

  it('reports auto state when target header is omitted for OpenCode and CommandCode', () => {
    const openCode = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://opencode.ai/inference/go/openai/v1',
      providerHeaders: [{ key: 'X-Custom', value: 'ok' }],
      apiKeyEntries: [{ headers: { 'X-Tenant': 't1' } }],
      includeKeyHeaders: true,
    });
    expect(openCode).toMatchObject({
      target: { provider: 'opencode', headerName: HEADER_OPENCODE_SESSION },
      state: 'auto',
      providerState: 'auto',
      hasPerKeyOverride: false,
      invalidKeyIndexes: [],
      dynamicKeyIndexes: [],
      staticKeyIndexes: [],
    });

    const commandCode = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://api.commandcode.ai/provider/v1',
      providerHeaders: [],
    });
    expect(commandCode).toMatchObject({
      target: { provider: 'commandcode', headerName: HEADER_COMMANDCODE_SESSION },
      state: 'auto',
      providerState: 'auto',
    });
  });

  it('reports static override case-insensitively and preserves consistency across save & reload', () => {
    const draftHeaders = [{ key: 'X-OpenCode-Session', value: 'ses_custom_static_01' }];
    const beforeSave = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://opencode.ai/zen/go/v1',
      providerHeaders: draftHeaders,
    });

    const saved = buildHeaderObject(draftHeaders);
    // Simulate server canonicalizing header casing on reload
    const reloadedEntries = headersToEntries({
      'X-Opencode-Session': saved['X-OpenCode-Session'],
    });
    const afterReload = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://opencode.ai/zen/go/v1',
      providerHeaders: reloadedEntries,
    });

    expect(beforeSave?.state).toBe('static');
    expect(afterReload?.state).toBe('static');
    expect(afterReload?.providerState).toBe('static');

    // Non-leading '$' stays a valid static literal (matches CPA vector allow_non_leading_dollar)
    const nonLeadingDollar = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://api.commandcode.ai/provider/v1',
      providerHeaders: [{ key: 'commandcode-session-id', value: 'sess$123' }],
    });
    expect(nonLeadingDollar?.state).toBe('static');
  });

  it('reports dynamic variable override for $CPA-SESSION-ID, embedded $CPA-SESSION-ID, and $<Header>', () => {
    const cpaVar = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://opencode.ai/inference/go/anthropic',
      providerHeaders: [{ key: 'X-OPENCODE-SESSION', value: '$cpa-session-id' }],
    });
    expect(cpaVar).toMatchObject({
      state: 'dynamic',
      providerState: 'dynamic',
      usesCpaSessionId: true,
    });

    const embeddedCpaVar = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://api.commandcode.ai/provider/v1',
      providerHeaders: [{ key: 'CommandCode-Session-Id', value: 'prefix-$CPA-SESSION-ID' }],
    });
    expect(embeddedCpaVar).toMatchObject({
      state: 'dynamic',
      usesCpaSessionId: true,
    });

    const customHeaderVar = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://api.commandcode.ai/provider/v1',
      providerHeaders: [{ key: 'commandcode-session-id', value: '$X-Client-Session-Id' }],
    });
    expect(customHeaderVar).toMatchObject({
      state: 'dynamic',
      usesCpaSessionId: false,
    });
  });

  it('reports invalid state for empty/whitespace, reserved words, >256 chars, control chars, and bare $', () => {
    const invalidValues = [
      '',
      '   ',
      'null',
      'UNDEFINED',
      'none',
      'nil',
      '[object Object]',
      '$',
      'x'.repeat(257),
      'abc\ndef',
      'abc\tdef',
      '会话-123',
    ];
    for (const rawValue of invalidValues) {
      const status = resolveSubscriptionSessionHeaderStatus({
        baseUrl: 'https://api.commandcode.ai/provider/v1',
        providerHeaders: [{ key: 'CommandCode-Session-Id', value: rawValue }],
      });
      expect(status?.state, `expected invalid for ${JSON.stringify(rawValue)}`).toBe('invalid');
    }
  });

  it('merges provider-level and per-key headers case-insensitively with severity invalid > dynamic > static > auto', () => {
    // Partial per-key dynamic override on Key #2
    const partialDynamic = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://opencode.ai/inference/go/openai/v1',
      providerHeaders: [],
      apiKeyEntries: [
        { headers: { 'X-Tenant': 'a' } },
        { headers: { 'X-OpenCode-Session': '$CPA-SESSION-ID' } },
      ],
      includeKeyHeaders: true,
    });
    expect(partialDynamic).toMatchObject({
      state: 'dynamic',
      providerState: 'auto',
      hasPerKeyOverride: true,
      dynamicKeyIndexes: [2],
      staticKeyIndexes: [],
      invalidKeyIndexes: [],
      usesCpaSessionId: true,
    });

    // When key_headers_v1 is disabled (includeKeyHeaders: false), per-key headers are ignored
    const keyHeadersDisabled = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://opencode.ai/inference/go/openai/v1',
      providerHeaders: [],
      apiKeyEntries: [{ headers: { 'X-OpenCode-Session': '$CPA-SESSION-ID' } }],
      includeKeyHeaders: false,
    });
    expect(keyHeadersDisabled).toMatchObject({
      state: 'auto',
      hasPerKeyOverride: false,
      keyStates: [],
    });

    // Provider static + Key #2 invalid + Key #3 dynamic -> invalid wins overall, per-key indexes annotated
    const mixedSeverity = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://opencode.ai/inference/go/openai/v1',
      providerHeaders: [{ key: 'x-opencode-session', value: 'static-provider-id' }],
      apiKeyEntries: [
        {},
        { headers: { 'X-OPENCODE-SESSION': 'null' } },
        { headers: { 'X-Opencode-Session': '$CPA-SESSION-ID' } },
      ],
      includeKeyHeaders: true,
    });
    expect(mixedSeverity).toMatchObject({
      state: 'invalid',
      providerState: 'static',
      hasPerKeyOverride: true,
      staticKeyIndexes: [1],
      invalidKeyIndexes: [2],
      dynamicKeyIndexes: [3],
      usesCpaSessionId: true,
    });

    // Provider invalid overridden by all keys with valid static headers -> effective state static
    const allKeysOverridden = resolveSubscriptionSessionHeaderStatus({
      baseUrl: 'https://opencode.ai/inference/go/openai/v1',
      providerHeaders: [{ key: 'x-opencode-session', value: 'undefined' }],
      apiKeyEntries: [
        { headers: { 'X-OPENCODE-SESSION': 'valid-key-1' } },
        { headers: { 'x-opencode-session': 'valid-key-2' } },
      ],
      includeKeyHeaders: true,
    });
    expect(allKeysOverridden).toMatchObject({
      state: 'static',
      providerState: 'invalid',
      staticKeyIndexes: [1, 2],
      invalidKeyIndexes: [],
    });
  });
});

describe('deriveSubscriptionHeaderValue & prepareProviderConnectivityProbe (F03)', () => {
  it('derives deterministic formatted values for OpenCode and CommandCode', () => {
    const oc1 = deriveSubscriptionHeaderValue('opencode', 'cpamp-probe', 'probe:abc-123');
    const oc2 = deriveSubscriptionHeaderValue('opencode', 'cpamp-probe', 'probe:abc-123');
    const ocOther = deriveSubscriptionHeaderValue('opencode', 'cpamp-probe', 'probe:xyz-789');
    expect(oc1).toBe(oc2);
    expect(oc1).not.toBe(ocOther);
    expect(oc1).toMatch(/^ses_[0-9a-f]{26}$/);
    expect(validateSubscriptionHeaderValue(oc1).valid).toBe(true);

    const cc1 = deriveSubscriptionHeaderValue('commandcode', 'cpamp-probe', 'probe:abc-123');
    const cc2 = deriveSubscriptionHeaderValue('commandcode', 'cpamp-probe', 'probe:abc-123');
    const ccOther = deriveSubscriptionHeaderValue('commandcode', 'cpamp-probe', 'probe:xyz-789');
    expect(cc1).toBe(cc2);
    expect(cc1).not.toBe(ccOther);
    expect(cc1).toMatch(/^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
    expect(validateSubscriptionHeaderValue(cc1).valid).toBe(true);
  });

  it('injects deterministic probe session headers on matched inference endpoints without mutating input headers', () => {
    const originalHeaders = {
      'Content-Type': 'application/json',
      Authorization: 'Bearer $TOKEN$',
      'X-Trace': '$CPA-SESSION-ID',
      'X-Prefixed': 'pre-$cpa-session-id-post',
      'X-Unresolvable': '$X-Client-Header',
      'X-Dollar-Literal': 'abc$123',
    };
    const snapshot = { ...originalHeaders };

    const first = prepareProviderConnectivityProbe(
      'https://opencode.ai/inference/go/openai/v1/chat/completions',
      originalHeaders,
      'probe-fixed-1'
    );
    const retry = prepareProviderConnectivityProbe(
      'https://opencode.ai/inference/go/openai/v1/chat/completions',
      originalHeaders,
      'probe-fixed-1'
    );

    expect(originalHeaders).toEqual(snapshot);
    expect(first.sessionProbe).toBe(true);
    expect(first.probeId).toBe('probe-fixed-1');
    expect(first.injectedSessionHeader).toBe(true);
    expect(first.headers).toEqual(retry.headers);
    expect(first.headers.Authorization).toBe('Bearer $TOKEN$');
    expect(first.headers['X-Trace']).toBe('probe-probe-fixed-1');
    expect(first.headers['X-Prefixed']).toBe('pre-probe-probe-fixed-1-post');
    expect(first.headers).not.toHaveProperty('X-Unresolvable');
    expect(first.headers['X-Dollar-Literal']).toBe('abc$123');
    expect(first.headers[HEADER_OPENCODE_SESSION]).toMatch(/^ses_[0-9a-f]{26}$/);
    expect(JSON.stringify(first.headers)).not.toContain('$CPA-SESSION-ID');
  });

  it('preserves bare $TOKEN$ header (Claude x-api-key authIndex), explicit static/invalid target headers, and expands explicit $CPA-SESSION-ID target header', () => {
    const claudeAuthIndexProbe = prepareProviderConnectivityProbe(
      'https://api.commandcode.ai/provider/v1/messages',
      {
        'Content-Type': 'application/json',
        'x-api-key': '$TOKEN$',
      },
      'probe-cc-1'
    );
    expect(claudeAuthIndexProbe.headers['x-api-key']).toBe('$TOKEN$');
    expect(claudeAuthIndexProbe.headers[HEADER_COMMANDCODE_SESSION]).toMatch(
      /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/
    );

    // Explicit static target header is preserved
    const explicitStatic = prepareProviderConnectivityProbe(
      'https://opencode.ai/zen/go/v1/chat/completions',
      { 'X-OpenCode-Session': 'my-fixed-session' },
      'probe-static-1'
    );
    expect(explicitStatic.injectedSessionHeader).toBe(false);
    expect(explicitStatic.headers['X-OpenCode-Session']).toBe('my-fixed-session');
    expect(explicitStatic.headers).not.toHaveProperty(HEADER_OPENCODE_SESSION);

    // Explicit $CPA-SESSION-ID target header is expanded rather than leaked literally
    const explicitCpaVar = prepareProviderConnectivityProbe(
      'https://opencode.ai/zen/go/v1/responses',
      { 'X-OpenCode-Session': '$CPA-SESSION-ID' },
      'probe-var-1'
    );
    expect(explicitCpaVar.injectedSessionHeader).toBe(false);
    expect(explicitCpaVar.headers['X-OpenCode-Session']).toBe('probe-probe-var-1');
    expect(JSON.stringify(explicitCpaVar.headers)).not.toContain('$CPA-SESSION-ID');

    // Explicit invalid target header is preserved untouched
    const explicitInvalid = prepareProviderConnectivityProbe(
      'https://api.commandcode.ai/provider/v1/responses',
      { 'CommandCode-Session-Id': 'null' },
      'probe-inv-1'
    );
    expect(explicitInvalid.injectedSessionHeader).toBe(false);
    expect(explicitInvalid.headers['CommandCode-Session-Id']).toBe('null');
  });

  it('does not inject session headers on non-inference or non-subscription endpoints', () => {
    const modelsProbe = prepareProviderConnectivityProbe(
      'https://opencode.ai/inference/go/openai/v1/models',
      { Authorization: 'Bearer sk-test' },
      'probe-models-1'
    );
    expect(modelsProbe.target).toBeNull();
    expect(modelsProbe.injectedSessionHeader).toBe(false);
    expect(modelsProbe.headers).toEqual({ Authorization: 'Bearer sk-test' });

    const genericOpenAI = prepareProviderConnectivityProbe(
      'https://api.openai.com/v1/chat/completions',
      { 'X-Session': '$CPA-SESSION-ID' },
      'probe-generic-1'
    );
    expect(genericOpenAI.target).toBeNull();
    expect(genericOpenAI.injectedSessionHeader).toBe(false);
    expect(genericOpenAI.headers).toEqual({ 'X-Session': 'probe-probe-generic-1' });
  });
});
