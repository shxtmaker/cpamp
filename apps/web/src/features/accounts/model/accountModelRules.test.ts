import { describe, expect, it } from 'vitest';
import {
  buildAccountModelRuleDiff,
  buildAccountModelRuleProjection,
  CAPABILITY_EXCLUDED_MODELS_OVERRIDE_V1,
  getAccountModelExclusionPriority,
  matchesAccountModelRule,
  resolveAccountInheritsOAuthExclusions,
  resolveAccountModelExclusionPriority,
  setEffectiveAccountModelExactRule,
  resolveAccountModelRuleIdentity,
  setAccountModelExactRule,
} from './accountModelRules';

describe('accountModelRules', () => {
  it('matches exact and wildcard rules case-insensitively', () => {
    expect(matchesAccountModelRule('GPT-5-Codex', 'gpt-5-codex')).toBe(true);
    expect(matchesAccountModelRule('gpt-5-mini', 'gpt-5-*')).toBe(true);
    expect(matchesAccountModelRule('gpt-5-mini', 'gpt-5.*')).toBe(false);
    expect(matchesAccountModelRule('claude-sonnet', '*-mini')).toBe(false);
  });

  it.each([
    ['v6.10.7', 'unknown'],
    ['v6.10.8', 'merge'],
    ['v7.3.3', 'merge'],
    ['8.0.32', 'merge'],
    ['8.0.33', 'override'],
    ['v8.0.45', 'override'],
    ['v8.0.55', 'override'],
    ['v8.1.29', 'override'],
    ['v8.1.0', 'override'],
    ['v8.0.31-12-gabc1234', 'merge'],
    ['v8.0.32-0-gabc1234', 'merge'],
    ['v8.0.32-0-gabc1234-dirty', 'unknown'],
    ['v8.0.32-3-gabc1234', 'unknown'],
    ['v8.0.33-0-gabc1234', 'override'],
    ['v8.0.33-1-gabc1234-dirty', 'override'],
    ['8.1.29-custom.9fa89aa419c4', 'override'],
    ['v8.1.29-custom.9FA89AA419C4', 'override'],
    ['8.0.33-custom.0123456789ab', 'override'],
    ['8.0.31-custom.9fa89aa419c4', 'merge'],
    ['8.0.20-custom.9fa89aa419c4', 'merge'],
    ['6.10.8-custom.9fa89aa419c4', 'merge'],
    ['8.0.32-custom.9fa89aa419c4', 'unknown'],
    ['6.10.7-custom.9fa89aa419c4', 'unknown'],
    ['5.0.0-custom.9fa89aa419c4', 'unknown'],
    ['8.1.29-custom.x', 'unknown'],
    ['8.1.29-custom...', 'unknown'],
    ['8.0.32-custom.dev', 'unknown'],
    ['8.1.29-custom.9fa89aa419c', 'unknown'],
    ['8.1.29-custom.9fa89aa419c4a', 'unknown'],
    ['8.1.29-custom.9fa89aa419c4-dirty', 'unknown'],
    ['v7.1.18-demo', 'unknown'],
    ['v8.0.40-dev', 'unknown'],
    [null, 'unknown'],
  ] as const)('maps CPA %s to %s exclusion precedence', (version, expected) => {
    expect(getAccountModelExclusionPriority(version)).toBe(expected);
  });

  it('resolves exclusion priority with 4-state capabilities taking precedence over version strings', () => {
    const overrideCaps = new Set([CAPABILITY_EXCLUDED_MODELS_OVERRIDE_V1]);
    // Loading and error states always fail closed as unknown even with recognized versions.
    expect(
      resolveAccountModelExclusionPriority({
        serverVersion: 'v8.1.29',
        capabilityState: 'loading',
        capabilities: overrideCaps,
      })
    ).toBe('unknown');
    expect(
      resolveAccountModelExclusionPriority({
        serverVersion: '8.1.29-custom.9fa89aa419c4',
        capabilityState: 'error',
        capabilities: overrideCaps,
      })
    ).toBe('unknown');

    // Ready + excluded_models_override_v1 wins even over unknown or conflicting older versions.
    expect(
      resolveAccountModelExclusionPriority({
        serverVersion: 'custom',
        capabilityState: 'ready',
        capabilities: overrideCaps,
      })
    ).toBe('override');
    expect(
      resolveAccountModelExclusionPriority({
        serverVersion: 'v7.3.3',
        capabilityState: 'ready',
        capabilities: overrideCaps,
      })
    ).toBe('override');
    expect(
      resolveAccountModelExclusionPriority({
        serverVersion: null,
        capabilityState: 'ready',
        capabilities: overrideCaps,
      })
    ).toBe('override');

    // Ready without excluded_models_override_v1 and unsupported fall back strictly to version rules.
    expect(
      resolveAccountModelExclusionPriority({
        serverVersion: '8.1.29-custom.9fa89aa419c4',
        capabilityState: 'ready',
        capabilities: new Set(['key_headers_v1']),
      })
    ).toBe('override');
    expect(
      resolveAccountModelExclusionPriority({
        serverVersion: '8.0.20-custom.9fa89aa419c4',
        capabilityState: 'unsupported',
        capabilities: new Set(),
      })
    ).toBe('merge');
    expect(
      resolveAccountModelExclusionPriority({
        serverVersion: '8.0.32-custom.9fa89aa419c4',
        capabilityState: 'unsupported',
        capabilities: new Set(),
      })
    ).toBe('unknown');
    expect(
      resolveAccountModelExclusionPriority({
        serverVersion: '8.1.29-custom.x',
        capabilityState: 'unsupported',
        capabilities: new Set(),
      })
    ).toBe('unknown');
  });

  it('resolves credential OAuth exclusion inheritance across v8 explicit fields and legacy fallbacks (F01)', () => {
    // Priority 1: explicit inherits_oauth_excluded_models boolean wins over conflicting auth_kind.
    expect(
      resolveAccountInheritsOAuthExclusions(
        { name: 'a.json', type: 'codex', inherits_oauth_excluded_models: false, auth_kind: 'oauth' },
        { type: 'codex', access_token: 'tok' }
      )
    ).toBe(false);
    expect(
      resolveAccountInheritsOAuthExclusions(
        { name: 'b.json', type: 'codex', inherits_oauth_excluded_models: true, auth_kind: 'apikey' },
        { type: 'codex', api_key: 'sk-1' }
      )
    ).toBe(true);
    expect(
      resolveAccountInheritsOAuthExclusions(null, {
        type: 'codex',
        inherits_oauth_excluded_models: false,
      })
    ).toBe(false);

    // Priority 2: explicit auth_kind.
    expect(
      resolveAccountInheritsOAuthExclusions({ name: 'k.json', type: 'codex', auth_kind: 'apikey' }, null)
    ).toBe(false);
    expect(
      resolveAccountInheritsOAuthExclusions(null, { type: 'codex', auth_kind: 'API_KEY' })
    ).toBe(false);
    expect(
      resolveAccountInheritsOAuthExclusions({ name: 'o.json', type: 'codex', auth_kind: 'oauth' }, null)
    ).toBe(true);

    // Priority 3: legacy CPA fallback (Codex SIWC, API key, OAuth tokens, unprovable -> 'unknown').
    expect(
      resolveAccountInheritsOAuthExclusions(
        { name: 'codex.json', type: 'codex', use_siwc: true },
        { type: 'codex', api_key: 'sk-1', use_siwc: true }
      )
    ).toBe(true);
    expect(
      resolveAccountInheritsOAuthExclusions(
        { name: 'codex.json', type: 'codex', siwc_bound: true },
        { type: 'codex' }
      )
    ).toBe(true);
    expect(
      resolveAccountInheritsOAuthExclusions(
        { name: 'codex.json', type: 'codex', use_siwc: false, siwc_bound: true },
        { type: 'codex', api_key: 'sk-1', use_siwc: false }
      )
    ).toBe(false);
    expect(
      resolveAccountInheritsOAuthExclusions(
        { name: 'codex-key.json', type: 'codex', account_type: 'api_key' },
        { type: 'codex' }
      )
    ).toBe(false);
    expect(
      resolveAccountInheritsOAuthExclusions(
        { name: 'codex-key.json', type: 'codex' },
        { type: 'codex', api_key: 'sk-codex-only' }
      )
    ).toBe(false);
    expect(
      resolveAccountInheritsOAuthExclusions(
        { name: 'codex-oauth.json', type: 'codex' },
        { type: 'codex', refresh_token: 'rt-1' }
      )
    ).toBe(true);
    expect(
      resolveAccountInheritsOAuthExclusions(
        { name: 'codex-oauth.json', type: 'codex', oauth_provider: 'openai' },
        { type: 'codex' }
      )
    ).toBe(true);
    expect(
      resolveAccountInheritsOAuthExclusions(
        { name: 'codex-oauth.json', type: 'codex', id_token: { sub: 'u1' } },
        { type: 'codex' }
      )
    ).toBe(true);
    // Unprovable bare file record fails closed as 'unknown'.
    expect(
      resolveAccountInheritsOAuthExclusions({ name: 'bare.json', type: 'codex' }, { type: 'codex' })
    ).toBe('unknown');

    // Codex SIWC toggle in record overrides stale list metadata until reload.
    expect(
      resolveAccountInheritsOAuthExclusions(
        {
          name: 'codex-key.json',
          type: 'codex',
          auth_kind: 'apikey',
          inherits_oauth_excluded_models: false,
          use_siwc: false,
        },
        { type: 'codex', auth_kind: 'apikey', api_key: 'sk-1', use_siwc: true }
      )
    ).toBe(true);
    expect(
      resolveAccountInheritsOAuthExclusions(
        {
          name: 'codex-key.json',
          type: 'codex',
          auth_kind: 'oauth',
          inherits_oauth_excluded_models: true,
          use_siwc: true,
        },
        { type: 'codex', auth_kind: 'apikey', api_key: 'sk-1', use_siwc: false }
      )
    ).toBe(false);
  });

  it('isolates file-based API key projection and exact edits from OAuth global exclusions (F01)', () => {
    const a = 'gpt-6-luna';
    const b = 'gpt-6.1-sol';

    const apiKeyProjection = buildAccountModelRuleProjection({
      provider: 'codex',
      runtimeModels: [{ id: a }, { id: b }],
      modelDefinitions: [{ id: a }, { id: b }],
      credentialRules: [],
      globalRules: { codex: [a] },
      globalRulesKnown: false,
      exclusionPriority: 'unknown',
      inheritsOAuthExclusions: false,
    });
    expect(apiKeyProjection.globalRules).toEqual([]);
    expect(apiKeyProjection.advancedGlobalRules).toEqual([]);
    expect(apiKeyProjection.rows.map((row) => [row.id, row.scope, row.globalPatterns])).toEqual([
      [a, 'available', []],
      [b, 'available', []],
    ]);

    // Disabling B on a file-based API key writes ONLY [B] and never copies global [A].
    expect(
      setEffectiveAccountModelExactRule({
        credentialRules: [],
        globalRules: [a],
        exclusionPriority: 'override',
        inheritsOAuthExclusions: false,
        modelId: b,
        excluded: true,
      })
    ).toEqual([b]);

    // Restoring A on a file-based API key succeeds even when OAuth global excludes [A].
    expect(
      setEffectiveAccountModelExactRule({
        credentialRules: [a],
        globalRules: [a],
        exclusionPriority: 'override',
        inheritsOAuthExclusions: false,
        modelId: a,
        excluded: false,
      })
    ).toEqual([]);

    // Unprovable credential type stays read-only and never copies global exclusions.
    const unknownInheritanceProjection = buildAccountModelRuleProjection({
      provider: 'codex',
      runtimeModels: [{ id: a }, { id: b }],
      modelDefinitions: [{ id: a }, { id: b }],
      credentialRules: [],
      globalRules: { codex: [a] },
      exclusionPriority: 'override',
      inheritsOAuthExclusions: 'unknown',
    });
    expect(unknownInheritanceProjection.rows.map((row) => [row.id, row.scope])).toEqual([
      [a, 'unknown'],
      [b, 'available'],
    ]);
    expect(
      setEffectiveAccountModelExactRule({
        credentialRules: [],
        globalRules: [a],
        exclusionPriority: 'override',
        inheritsOAuthExclusions: 'unknown',
        modelId: b,
        excluded: true,
      })
    ).toBeNull();
  });

  it('shows effective exclusions instead of inactive global matches for newer CPA', () => {
    const args = {
      provider: 'codex',
      runtimeModels: [{ id: 'gpt-5.6-terra' }, { id: 'gpt-6-luna' }],
      modelDefinitions: [],
      credentialRules: ['gpt-6-luna'],
      globalRules: { codex: ['gpt-5.6-terra'] },
    };
    const overridden = buildAccountModelRuleProjection({
      ...args,
      exclusionPriority: 'override',
    });
    expect(overridden.rows.map((row) => [row.id, row.scope, row.globalPatterns])).toEqual([
      ['gpt-5.6-terra', 'available', []],
      ['gpt-6-luna', 'credential', []],
    ]);
    const merged = buildAccountModelRuleProjection({ ...args, exclusionPriority: 'merge' });
    expect(merged.rows.map((row) => [row.id, row.scope, row.globalPatterns])).toEqual([
      ['gpt-5.6-terra', 'global', ['gpt-5.6-terra']],
      ['gpt-6-luna', 'credential', []],
    ]);
  });

  it('applies override precedence on the embedded CPA v8.1.29 baseline', () => {
    const priority = getAccountModelExclusionPriority('v8.1.29');
    expect(priority).toBe('override');
    const projection = buildAccountModelRuleProjection({
      provider: 'codex',
      runtimeModels: [{ id: 'gpt-5.6-terra' }, { id: 'gpt-6-luna' }],
      modelDefinitions: [],
      credentialRules: ['gpt-6-luna'],
      globalRules: { codex: ['gpt-5.6-terra'] },
      exclusionPriority: priority,
    });
    expect(projection.rows.map((row) => [row.id, row.scope, row.globalPatterns])).toEqual([
      ['gpt-5.6-terra', 'available', []],
      ['gpt-6-luna', 'credential', []],
    ]);
  });

  it('restores global exclusions when the credential list becomes empty', () => {
    const p = buildAccountModelRuleProjection({
      provider: 'codex',
      runtimeModels: [{ id: 'gpt-5.6-terra' }],
      modelDefinitions: [],
      credentialRules: [],
      globalRules: { codex: ['gpt-5.6-terra'] },
      exclusionPriority: 'override',
    });
    expect(p.rows[0].scope).toBe('global');
  });

  it('does not classify conflicting global-only exclusions when CPA precedence is unknown', () => {
    const p = buildAccountModelRuleProjection({
      provider: 'codex',
      runtimeModels: [{ id: 'gpt-5.6-terra' }, { id: 'gpt-6-luna' }],
      modelDefinitions: [],
      credentialRules: ['gpt-6-luna'],
      globalRules: { codex: ['gpt-5.6-terra'] },
      exclusionPriority: 'unknown',
    });
    expect(p.rows.map((row) => row.scope)).toEqual(['unknown', 'credential']);
  });

  it('copies global exclusions before the first credential-only edit', () => {
    expect(
      setEffectiveAccountModelExactRule({
        credentialRules: [],
        globalRules: ['gpt-5.6-terra'],
        exclusionPriority: 'override',
        modelId: 'gpt-6-luna',
        excluded: true,
      })
    ).toEqual(['gpt-5.6-terra', 'gpt-6-luna']);
  });

  it('rejects an empty override that would re-enable a globally denied exact model', () => {
    expect(
      setEffectiveAccountModelExactRule({
        credentialRules: [],
        globalRules: ['gpt-5.6-terra'],
        exclusionPriority: 'override',
        modelId: 'gpt-5.6-terra',
        excluded: false,
      })
    ).toBeNull();
    expect(
      setEffectiveAccountModelExactRule({
        credentialRules: ['gpt-5.6-terra'],
        globalRules: ['gpt-5.6-terra'],
        exclusionPriority: 'override',
        modelId: 'gpt-5.6-terra',
        excluded: false,
      })
    ).toBeNull();
  });

  it('keeps wildcard exclusions intact when editing a different exact model', () => {
    expect(
      setEffectiveAccountModelExactRule({
        credentialRules: [],
        globalRules: ['gpt-5.*'],
        exclusionPriority: 'override',
        modelId: 'gpt-6-luna',
        excluded: true,
      })
    ).toEqual(['gpt-5.*', 'gpt-6-luna']);
  });

  it('combines runtime models, excluded definitions, and custom exact rules', () => {
    const projection = buildAccountModelRuleProjection({
      provider: 'codex',
      runtimeModels: [{ id: 'gpt-5-codex', display_name: 'Codex' }],
      modelDefinitions: [
        { id: 'gpt-5-codex', display_name: 'Codex static' },
        { id: 'gpt-5-mini', display_name: 'Mini' },
        { id: 'unrelated-model' },
      ],
      credentialRules: ['gpt-5-mini', 'custom-private-model'],
      globalRules: { codex: ['gpt-5-*'] },
    });

    expect(projection.rows.map((row) => row.id)).toEqual(['gpt-5-codex', 'gpt-5-mini']);
    expect(projection.rows[0]).toMatchObject({
      runtimeAvailable: true,
      scope: 'global',
    });
    expect(projection.rows[1]).toMatchObject({
      runtimeAvailable: false,
      scope: 'both',
      hasCredentialExactRule: true,
    });
    expect(projection.advancedCredentialRules).toEqual(['custom-private-model']);
    expect(projection.advancedGlobalRules).toEqual(['gpt-5-*']);
  });

  it('preserves the provider model id while using a normalized key for matching', () => {
    const projection = buildAccountModelRuleProjection({
      provider: 'codex',
      runtimeModels: [{ id: 'GPT-5-Codex', display_name: 'Codex' }],
      modelDefinitions: [{ id: 'gpt-5-codex', display_name: 'Static Codex' }],
      credentialRules: ['gpt-5-codex'],
      globalRules: {},
    });

    expect(projection.rows).toHaveLength(1);
    expect(projection.rows[0]).toMatchObject({
      id: 'GPT-5-Codex',
      display_name: 'Codex',
      hasCredentialExactRule: true,
      scope: 'credential',
    });
  });

  it('combines Gemini and Gemini CLI global rule aliases', () => {
    const projection = buildAccountModelRuleProjection({
      provider: 'gemini-cli',
      runtimeModels: [{ id: 'gemini-2.5-pro' }, { id: 'gemini-2.5-flash' }],
      modelDefinitions: [],
      credentialRules: [],
      globalRules: {
        gemini: ['gemini-2.5-pro'],
        'gemini-cli': ['gemini-2.5-flash'],
      },
    });

    expect(projection.rows.every((row) => row.scope === 'global')).toBe(true);
    expect(projection.globalRules).toEqual(['gemini-2.5-flash', 'gemini-2.5-pro']);
  });

  it('marks wildcard-only credential exclusions as advanced rules', () => {
    const projection = buildAccountModelRuleProjection({
      provider: 'claude',
      runtimeModels: [],
      modelDefinitions: [{ id: 'claude-sonnet' }, { id: 'claude-haiku' }],
      credentialRules: ['claude-*'],
      globalRules: {},
    });

    expect(projection.rows).toHaveLength(2);
    expect(projection.rows.every((row) => row.hasCredentialWildcardRule)).toBe(true);
    expect(projection.advancedCredentialRules).toEqual(['claude-*']);
  });

  it('keeps unknown global state distinct and projects shared-source exclusions', () => {
    const unknownProjection = buildAccountModelRuleProjection({
      provider: 'codex',
      runtimeModels: [{ id: 'unknown-model' }],
      modelDefinitions: [],
      credentialRules: [],
      globalRules: { codex: ['unknown-model'] },
      globalRulesKnown: false,
    });
    const sharedProjection = buildAccountModelRuleProjection({
      provider: 'codex',
      runtimeModels: [{ id: 'shared-model' }, { id: 'shared-global-model' }],
      modelDefinitions: [],
      credentialRules: ['shared-model', 'shared-global-model'],
      globalRules: { codex: ['shared-global-model'] },
      credentialRulesShared: true,
    });

    expect(unknownProjection.rows).toMatchObject([{ id: 'unknown-model', scope: 'unknown' }]);
    expect(sharedProjection.rows).toMatchObject([
      { id: 'shared-model', scope: 'shared' },
      { id: 'shared-global-model', scope: 'shared-global' },
    ]);
  });

  it('adds and removes only the selected exact rule', () => {
    expect(setAccountModelExactRule(['gpt-*'], 'GPT-5-Codex', true)).toEqual([
      'gpt-*',
      'gpt-5-codex',
    ]);
    expect(setAccountModelExactRule(['gpt-*', 'gpt-5-codex'], 'gpt-5-codex', false)).toEqual([
      'gpt-*',
    ]);
  });

  it('builds added, removed, and unchanged rule previews', () => {
    expect(buildAccountModelRuleDiff('model-a\nmodel-b', 'model-b, model-c')).toEqual({
      added: ['model-c'],
      removed: ['model-a'],
      unchanged: ['model-b'],
    });
  });

  it('resolves prefixed runtime model to canonical rule id using static definitions (Case 1)', () => {
    const projection = buildAccountModelRuleProjection({
      provider: 'codex',
      credentialPrefix: 'haochi',
      runtimeModels: [{ id: 'haochi/gpt-5.5' }],
      modelDefinitions: [{ id: 'gpt-5.5' }],
      credentialRules: [],
      globalRules: {},
    });

    expect(projection.rows).toHaveLength(1);
    expect(projection.rows[0]).toMatchObject({
      id: 'haochi/gpt-5.5',
      ruleModelId: 'gpt-5.5',
      ruleModelIdResolved: true,
      runtimeAvailable: true,
    });
  });

  it('matches canonical exact rule against prefixed runtime model (Case 2)', () => {
    const projection = buildAccountModelRuleProjection({
      provider: 'codex',
      credentialPrefix: 'haochi',
      runtimeModels: [{ id: 'haochi/gpt-5.5' }],
      modelDefinitions: [{ id: 'gpt-5.5' }],
      credentialRules: ['gpt-5.5'],
      globalRules: {},
    });

    expect(projection.rows).toHaveLength(1);
    expect(projection.rows[0]).toMatchObject({
      id: 'haochi/gpt-5.5',
      ruleModelId: 'gpt-5.5',
      scope: 'credential',
      hasCredentialExactRule: true,
    });
  });

  it('does not treat historical prefixed exact rule as matching and moves it to advanced rules (Case 3)', () => {
    const projection = buildAccountModelRuleProjection({
      provider: 'codex',
      credentialPrefix: 'haochi',
      runtimeModels: [{ id: 'haochi/gpt-5.5' }],
      modelDefinitions: [{ id: 'gpt-5.5' }],
      credentialRules: ['haochi/gpt-5.5'],
      globalRules: {},
    });

    expect(projection.rows).toHaveLength(1);
    expect(projection.rows[0]).toMatchObject({
      id: 'haochi/gpt-5.5',
      ruleModelId: 'gpt-5.5',
      scope: 'available',
      hasCredentialExactRule: false,
    });
    expect(projection.advancedCredentialRules).toContain('haochi/gpt-5.5');
  });

  it('matches canonical wildcard against prefixed runtime model (Case 4)', () => {
    const projection = buildAccountModelRuleProjection({
      provider: 'codex',
      credentialPrefix: 'haochi',
      runtimeModels: [{ id: 'haochi/gpt-5-codex' }],
      modelDefinitions: [{ id: 'gpt-5-codex' }],
      credentialRules: ['gpt-5-*'],
      globalRules: {},
    });

    expect(projection.rows).toHaveLength(1);
    expect(projection.rows[0]).toMatchObject({
      id: 'haochi/gpt-5-codex',
      ruleModelId: 'gpt-5-codex',
      scope: 'credential',
      hasCredentialWildcardRule: true,
      hasCredentialExactRule: false,
    });
  });

  it('prioritizes exact definition match over prefix removal for slash model ids (Case 5)', () => {
    const identity = resolveAccountModelRuleIdentity({
      modelId: 'haochi/foo',
      credentialPrefix: 'haochi',
      modelDefinitions: [{ id: 'haochi/foo' }, { id: 'foo' }],
    });

    expect(identity).toEqual({
      ruleModelId: 'haochi/foo',
      ruleModelIdResolved: true,
    });

    const projection = buildAccountModelRuleProjection({
      provider: 'codex',
      credentialPrefix: 'haochi',
      runtimeModels: [{ id: 'haochi/foo' }],
      modelDefinitions: [{ id: 'haochi/foo' }, { id: 'foo' }],
      credentialRules: ['haochi/foo'],
      globalRules: {},
    });

    expect(projection.rows[0]).toMatchObject({
      id: 'haochi/foo',
      ruleModelId: 'haochi/foo',
      ruleModelIdResolved: true,
      hasCredentialExactRule: true,
      scope: 'credential',
    });
  });

  it('does not strip similar prefix without full slash segment (Case 6)', () => {
    const identity = resolveAccountModelRuleIdentity({
      modelId: 'haochi2/gpt-5.5',
      credentialPrefix: 'haochi',
      modelDefinitions: [{ id: 'gpt-5.5' }],
    });

    expect(identity).toEqual({
      ruleModelId: 'haochi2/gpt-5.5',
      ruleModelIdResolved: true,
    });
  });

  it('resolves prefix case-insensitively (Case 7)', () => {
    const identity = resolveAccountModelRuleIdentity({
      modelId: 'haochi/GPT-5.5',
      credentialPrefix: 'HaoChi',
      modelDefinitions: [{ id: 'gpt-5.5' }],
    });

    expect(identity).toEqual({
      ruleModelId: 'gpt-5.5',
      ruleModelIdResolved: true,
    });
  });

  it.each(['haochi', 'haochi/', '/haochi', '/haochi/', '  /haochi/  '])(
    'normalizes equivalent prefix variation "%s" to canonical rule id',
    (credentialPrefix) => {
      const identity = resolveAccountModelRuleIdentity({
        modelId: 'haochi/gpt-5.5',
        credentialPrefix,
        modelDefinitions: [{ id: 'gpt-5.5' }],
      });

      expect(identity).toEqual({
        ruleModelId: 'gpt-5.5',
        ruleModelIdResolved: true,
      });

      const projection = buildAccountModelRuleProjection({
        provider: 'codex',
        credentialPrefix,
        runtimeModels: [{ id: 'haochi/gpt-5.5' }],
        modelDefinitions: [{ id: 'gpt-5.5' }],
        credentialRules: [],
        globalRules: {},
      });

      expect(projection.rows).toHaveLength(1);
      expect(projection.rows[0]).toMatchObject({
        id: 'haochi/gpt-5.5',
        ruleModelId: 'gpt-5.5',
        ruleModelIdResolved: true,
        runtimeAvailable: true,
      });

      const updatedRules = setAccountModelExactRule(
        projection.credentialRules,
        projection.rows[0].ruleModelId,
        true,
        projection.rows[0].equivalentRuntimeModelIds
      );

      expect(updatedRules).toEqual(['gpt-5.5']);
    }
  );

  it('fails closed as unknown when prefixed candidate cannot be verified (Case 8)', () => {
    const projection = buildAccountModelRuleProjection({
      provider: 'codex',
      credentialPrefix: 'haochi',
      runtimeModels: [{ id: 'haochi/private-model' }],
      modelDefinitions: [],
      credentialRules: ['haochi/private-model'],
      globalRules: {},
    });

    expect(projection.rows).toHaveLength(1);
    expect(projection.rows[0]).toMatchObject({
      id: 'haochi/private-model',
      ruleModelId: 'haochi/private-model',
      ruleModelIdResolved: false,
      scope: 'unknown',
      credentialPatterns: [],
      globalPatterns: [],
      hasCredentialExactRule: false,
      hasCredentialWildcardRule: false,
    });
    expect(projection.advancedCredentialRules).toEqual(['haochi/private-model']);
  });

  it('preserves both runtime routes without merging when force-model-prefix is false (Case 9)', () => {
    const projection = buildAccountModelRuleProjection({
      provider: 'codex',
      credentialPrefix: 'haochi',
      runtimeModels: [{ id: 'gpt-5.5' }, { id: 'haochi/gpt-5.5' }],
      modelDefinitions: [{ id: 'gpt-5.5' }],
      credentialRules: ['gpt-5.5'],
      globalRules: {},
    });

    expect(projection.rows).toHaveLength(2);
    expect(projection.rows[0]).toMatchObject({
      id: 'gpt-5.5',
      ruleModelId: 'gpt-5.5',
      ruleModelIdResolved: true,
      scope: 'credential',
      hasCredentialExactRule: true,
      equivalentRuntimeModelIds: ['gpt-5.5', 'haochi/gpt-5.5'],
    });
    expect(projection.rows[1]).toMatchObject({
      id: 'haochi/gpt-5.5',
      ruleModelId: 'gpt-5.5',
      ruleModelIdResolved: true,
      scope: 'credential',
      hasCredentialExactRule: true,
      equivalentRuntimeModelIds: ['gpt-5.5', 'haochi/gpt-5.5'],
    });
  });

  it('cleans up legacy prefixed exact rule when disabling model (Case 10)', () => {
    const result = setAccountModelExactRule(['haochi/gpt-5.5'], 'gpt-5.5', true, [
      'gpt-5.5',
      'haochi/gpt-5.5',
    ]);

    expect(result).toEqual(['gpt-5.5']);
  });

  it('restores exact model by removing canonical and legacy exact rules while keeping wildcards (Case 11)', () => {
    const result = setAccountModelExactRule(
      ['gpt-*', 'gpt-5.5', 'haochi/gpt-5.5'],
      'gpt-5.5',
      false,
      ['gpt-5.5', 'haochi/gpt-5.5']
    );

    expect(result).toEqual(['gpt-*']);
  });
});
