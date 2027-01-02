import type { AuthFileModelItem } from '@/features/authFiles/constants';
import {
  getProviderRecordValues,
  isAuthFileSiwcBound,
  normalizeExcludedModels,
  normalizeProviderKey,
  parseDisableCoolingValue,
  parseExcludedModelsText,
} from '@/features/authFiles/constants';
import type { AuthFileItem } from '@/types';

export type AccountModelExclusionPriority = 'merge' | 'override' | 'unknown';
export type AccountModelCapabilityResolutionState = 'loading' | 'ready' | 'unsupported' | 'error';
export type AccountOAuthExclusionInheritance = boolean | 'unknown';

export const CAPABILITY_EXCLUDED_MODELS_OVERRIDE_V1 = 'excluded_models_override_v1';

// Official CPA releases merge credential and global OAuth exclusions from v6.10.8
// through v8.0.32; v8.0.33+ gives nonempty credential exclusions priority over global
// exclusions, and an empty credential list inherits them.
const CPA_RELEASE_VERSION_PATTERN = /^v?(\d+)\.(\d+)\.(\d+)$/i;
const CPA_GIT_DESCRIBE_VERSION_PATTERN = /^v?(\d+)\.(\d+)\.(\d+)-(\d+)-g([0-9a-f]+)(-dirty)?$/i;
// Strict 12-hex short SHA fallback for legacy controlled fork archive builds only
// (scripts/build-custom-cpa-archives.py). A 12-hex short SHA does not prove arbitrary
// external branch behavior, so capability detection takes precedence whenever available
// and the v8.0.32 boundary build remains 'unknown'.
const CPA_CONTROLLED_CUSTOM_VERSION_PATTERN = /^v?(\d+)\.(\d+)\.(\d+)-custom\.([0-9a-f]{12})$/i;
const FIRST_VERIFIED_MERGE_VERSION = [6, 10, 8] as const;
const LAST_MERGE_VERSION = [8, 0, 32] as const;

const compareVersion = (current: readonly number[], baseline: readonly number[]) => {
  for (let index = 0; index < baseline.length; index += 1) {
    const difference = current[index] - baseline[index];
    if (difference !== 0) return difference;
  }
  return 0;
};

export const getAccountModelExclusionPriority = (
  serverVersion?: string | null
): AccountModelExclusionPriority => {
  const normalizedVersion = serverVersion?.trim() ?? '';
  const describeMatch = normalizedVersion.match(CPA_GIT_DESCRIBE_VERSION_PATTERN);
  const releaseMatch = describeMatch ? null : normalizedVersion.match(CPA_RELEASE_VERSION_PATTERN);
  const customMatch =
    describeMatch || releaseMatch
      ? null
      : normalizedVersion.match(CPA_CONTROLLED_CUSTOM_VERSION_PATTERN);
  const match = describeMatch ?? releaseMatch ?? customMatch;
  if (!match) return 'unknown';
  const version = match.slice(1, 4).map((segment) => Number.parseInt(segment, 10));
  if (compareVersion(version, FIRST_VERIFIED_MERGE_VERSION) < 0) return 'unknown';
  const comparison = compareVersion(version, LAST_MERGE_VERSION);
  if (comparison > 0) return 'override';
  if (comparison < 0) return 'merge';
  // Controlled custom builds at the v8.0.32 boundary cannot prove whether the
  // precedence change is included without explicit capability negotiation.
  if (customMatch) return 'unknown';
  // A describe at distance 0 is exactly the v8.0.32 tag; later commits may or may
  // not include the precedence change, and a dirty worktree cannot prove the build
  // matches the tag bytes at all.
  if (!describeMatch) return 'merge';
  if (Number.parseInt(describeMatch[4], 10) !== 0) return 'unknown';
  // A dirty worktree cannot prove the build matches the v8.0.32 tag bytes.
  return normalizedVersion.toLowerCase().endsWith('-dirty') ? 'unknown' : 'merge';
};

const hasCapabilityKey = (
  capabilities: ReadonlySet<string> | readonly string[] | null | undefined,
  key: string
): boolean => {
  if (!capabilities) return false;
  if (capabilities instanceof Set) return capabilities.has(key);
  if (typeof (capabilities as ReadonlySet<string>).has === 'function') {
    return (capabilities as ReadonlySet<string>).has(key);
  }
  return Array.isArray(capabilities) && capabilities.includes(key);
};

export type ResolveAccountModelExclusionPriorityOptions = {
  serverVersion?: string | null;
  capabilityState: AccountModelCapabilityResolutionState;
  capabilities?: ReadonlySet<string> | readonly string[] | null;
};

export const resolveAccountModelExclusionPriority = ({
  serverVersion,
  capabilityState,
  capabilities,
}: ResolveAccountModelExclusionPriorityOptions): AccountModelExclusionPriority => {
  if (capabilityState === 'loading' || capabilityState === 'error') {
    return 'unknown';
  }
  if (
    capabilityState === 'ready' &&
    hasCapabilityKey(capabilities, CAPABILITY_EXCLUDED_MODELS_OVERRIDE_V1)
  ) {
    return 'override';
  }
  return getAccountModelExclusionPriority(serverVersion);
};

const isPlainRecord = (value: unknown): value is Record<string, unknown> =>
  Boolean(value) && typeof value === 'object' && !Array.isArray(value);

const readOptionalBooleanField = (
  source: Record<string, unknown> | null | undefined,
  ...keys: string[]
): boolean | undefined => {
  if (!source) return undefined;
  for (const key of keys) {
    const value = source[key];
    if (typeof value === 'boolean') return value;
  }
  for (const containerKey of ['attributes', 'metadata']) {
    const nested = source[containerKey];
    if (!isPlainRecord(nested)) continue;
    for (const key of keys) {
      const value = nested[key];
      if (typeof value === 'boolean') return value;
    }
  }
  return undefined;
};

const readOptionalParsedBooleanField = (
  source: Record<string, unknown> | null | undefined,
  ...keys: string[]
): boolean | undefined => {
  if (!source) return undefined;
  for (const key of keys) {
    const parsed = parseDisableCoolingValue(source[key]);
    if (parsed !== undefined) return parsed;
  }
  for (const containerKey of ['attributes', 'metadata']) {
    const nested = source[containerKey];
    if (!isPlainRecord(nested)) continue;
    for (const key of keys) {
      const parsed = parseDisableCoolingValue(nested[key]);
      if (parsed !== undefined) return parsed;
    }
  }
  return undefined;
};

const readOptionalStringField = (
  source: Record<string, unknown> | null | undefined,
  ...keys: string[]
): string => {
  if (!source) return '';
  for (const key of keys) {
    const value = source[key];
    if (typeof value === 'string') {
      const trimmed = value.trim();
      if (trimmed) return trimmed;
    }
  }
  for (const containerKey of ['attributes', 'metadata']) {
    const nested = source[containerKey];
    if (!isPlainRecord(nested)) continue;
    for (const key of keys) {
      const value = nested[key];
      if (typeof value === 'string') {
        const trimmed = value.trim();
        if (trimmed) return trimmed;
      }
    }
  }
  return '';
};

const hasNonEmptyStringOrObject = (value: unknown): boolean => {
  if (typeof value === 'string') return value.trim().length > 0;
  if (isPlainRecord(value)) return Object.keys(value).length > 0;
  return false;
};

const hasClearOAuthTokenFields = (
  source: Record<string, unknown> | null | undefined
): boolean => {
  if (!source) return false;
  const oauthKeys = [
    'refresh_token',
    'refreshToken',
    'access_token',
    'accessToken',
    'id_token',
    'idToken',
    'oauth_provider',
    'oauthProvider',
  ];
  for (const key of oauthKeys) {
    if (hasNonEmptyStringOrObject(source[key])) return true;
  }
  for (const containerKey of ['tokens', 'credentials', 'token', 'metadata', 'attributes']) {
    const nested = source[containerKey];
    if (!isPlainRecord(nested)) continue;
    for (const key of oauthKeys) {
      if (hasNonEmptyStringOrObject(nested[key])) return true;
    }
  }
  if (isPlainRecord(source.service_account) && Object.keys(source.service_account).length > 0) {
    return true;
  }
  return false;
};

const isApiKeyKindValue = (value: string): boolean => {
  const normalized = value.trim().toLowerCase();
  return normalized === 'apikey' || normalized === 'api_key' || normalized === 'api-key';
};

/**
 * Resolves whether a credential inherits OAuth global excluded-models rules.
 * Mirrors CPA's `InheritsOAuthExcludedModels` runtime classification:
 * 1. Explicit `inherits_oauth_excluded_models` boolean from CPA v8 `/auth-files`
 * 2. Explicit `auth_kind` (`!== 'apikey'`)
 * 3. Conservative legacy fallback (Codex SIWC -> true; API key without OAuth tokens -> false;
 *    clear OAuth token fields -> true; unprovable records -> 'unknown').
 */
export const resolveAccountInheritsOAuthExclusions = (
  file?: AuthFileItem | Record<string, unknown> | null,
  record?: Record<string, unknown> | null
): AccountOAuthExclusionInheritance => {
  const fileRecord = isPlainRecord(file) ? file : null;
  const sourceRecord = isPlainRecord(record) ? record : null;

  const provider = normalizeProviderKey(
    readOptionalStringField(sourceRecord, 'type', 'provider') ||
      readOptionalStringField(fileRecord, 'type', 'provider')
  );
  const isCodex = provider === 'codex';
  const fileUseSiwc = isCodex
    ? readOptionalParsedBooleanField(fileRecord, 'use_siwc', 'useSiwc')
    : undefined;
  const recordUseSiwc = isCodex
    ? readOptionalParsedBooleanField(sourceRecord, 'use_siwc', 'useSiwc')
    : undefined;
  const codexSiwcToggledInRecord =
    isCodex &&
    recordUseSiwc !== undefined &&
    fileUseSiwc !== undefined &&
    recordUseSiwc !== fileUseSiwc;

  if (codexSiwcToggledInRecord) {
    if (recordUseSiwc) return true;
  } else {
    const fileExplicitInherits = readOptionalBooleanField(
      fileRecord,
      'inherits_oauth_excluded_models',
      'inheritsOAuthExcludedModels'
    );
    if (fileExplicitInherits !== undefined) {
      return fileExplicitInherits;
    }
    const recordExplicitInherits = readOptionalBooleanField(
      sourceRecord,
      'inherits_oauth_excluded_models',
      'inheritsOAuthExcludedModels'
    );
    if (recordExplicitInherits !== undefined) {
      return recordExplicitInherits;
    }
  }

  const effectiveCodexUseSiwc = recordUseSiwc ?? fileUseSiwc;
  if (isCodex && effectiveCodexUseSiwc === true) {
    return true;
  }

  if (!codexSiwcToggledInRecord) {
    const fileAuthKind = readOptionalStringField(fileRecord, 'auth_kind', 'authKind');
    if (fileAuthKind) {
      return !isApiKeyKindValue(fileAuthKind);
    }
  }
  const recordAuthKind = readOptionalStringField(sourceRecord, 'auth_kind', 'authKind');
  if (recordAuthKind) {
    return !isApiKeyKindValue(recordAuthKind);
  }

  const accountType = (
    readOptionalStringField(fileRecord, 'account_type', 'accountType') ||
    readOptionalStringField(sourceRecord, 'account_type', 'accountType')
  ).toLowerCase();
  if (accountType === 'api_key' || accountType === 'apikey' || accountType === 'api-key') {
    return false;
  }

  const hasOAuthTokens =
    hasClearOAuthTokenFields(sourceRecord) || hasClearOAuthTokenFields(fileRecord);
  const hasApiKey =
    readOptionalStringField(sourceRecord, 'api_key', 'apiKey').length > 0 ||
    readOptionalStringField(fileRecord, 'api_key', 'apiKey').length > 0;

  if (hasApiKey && !hasOAuthTokens) {
    return false;
  }

  if (hasOAuthTokens) {
    return true;
  }

  if (
    isCodex &&
    effectiveCodexUseSiwc !== false &&
    isAuthFileSiwcBound({
      file: fileRecord as AuthFileItem | null,
      record: sourceRecord,
    })
  ) {
    return true;
  }

  return 'unknown';
};

export type AccountModelRuleScope =
  | 'available'
  | 'unknown'
  | 'credential'
  | 'shared'
  | 'global'
  | 'both'
  | 'shared-global';

export type AccountModelRuleRow = AuthFileModelItem & {
  runtimeAvailable: boolean;
  scope: AccountModelRuleScope;
  credentialPatterns: string[];
  globalPatterns: string[];
  hasCredentialExactRule: boolean;
  hasCredentialWildcardRule: boolean;
  ruleModelId: string;
  ruleModelIdResolved: boolean;
  equivalentRuntimeModelIds: string[];
};

export type AccountModelRuleProjection = {
  rows: AccountModelRuleRow[];
  credentialRules: string[];
  globalRules: string[];
  advancedCredentialRules: string[];
  advancedGlobalRules: string[];
};

export type AccountModelRuleDiff = {
  added: string[];
  removed: string[];
  unchanged: string[];
};

type BuildAccountModelRuleProjectionOptions = {
  provider: string;
  runtimeModels: AuthFileModelItem[];
  modelDefinitions: AuthFileModelItem[];
  credentialRules: string[];
  globalRules: Record<string, string[]>;
  globalRulesKnown?: boolean;
  credentialRulesShared?: boolean;
  credentialPrefix?: string;
  exclusionPriority?: AccountModelExclusionPriority;
  inheritsOAuthExclusions?: AccountOAuthExclusionInheritance;
};

const normalizeModelId = (value: string): string => value.trim().toLowerCase();

const buildPatternMatcher = (pattern: string): RegExp => {
  const regexSafePattern = pattern
    .split('*')
    .map((segment) => segment.replace(/[.*+?^${}()|[\]\\]/g, '\\$&'))
    .join('.*');
  return new RegExp(`^${regexSafePattern}$`, 'i');
};

export const matchesAccountModelRule = (modelId: string, pattern: string): boolean => {
  const normalizedModelId = normalizeModelId(modelId);
  const normalizedPattern = normalizeModelId(pattern);
  if (!normalizedModelId || !normalizedPattern) return false;
  if (!normalizedPattern.includes('*')) return normalizedModelId === normalizedPattern;
  return buildPatternMatcher(normalizedPattern).test(normalizedModelId);
};

const findMatchingRules = (modelId: string, rules: string[]): string[] =>
  rules.filter((rule) => matchesAccountModelRule(modelId, rule));

const mergeModelItem = (
  existing: AuthFileModelItem | undefined,
  incoming: AuthFileModelItem
): AuthFileModelItem => ({
  ...incoming,
  ...existing,
  id: existing?.id || incoming.id,
  display_name: existing?.display_name || incoming.display_name,
  type: existing?.type || incoming.type,
  owned_by: existing?.owned_by || incoming.owned_by,
});

const getGlobalRulesForProvider = (
  provider: string,
  globalRules: Record<string, string[]>
): string[] => normalizeExcludedModels(getProviderRecordValues(globalRules, provider).flat());

export type ResolvedAccountModelRuleIdentity = {
  ruleModelId: string;
  ruleModelIdResolved: boolean;
};

export const resolveAccountModelRuleIdentity = ({
  modelId,
  credentialPrefix,
  modelDefinitions,
}: {
  modelId: string;
  credentialPrefix?: string;
  modelDefinitions: AuthFileModelItem[];
}): ResolvedAccountModelRuleIdentity => {
  const trimmedId = modelId.trim();
  const normalizedId = normalizeModelId(trimmedId);
  if (!normalizedId) {
    return { ruleModelId: trimmedId, ruleModelIdResolved: false };
  }

  const definitionsMap = new Map<string, AuthFileModelItem>();
  for (const def of modelDefinitions) {
    const key = normalizeModelId(def.id);
    if (key && !definitionsMap.has(key)) {
      definitionsMap.set(key, def);
    }
  }

  // Priority 1: exact definition match
  const exactDef = definitionsMap.get(normalizedId);
  if (exactDef) {
    return {
      ruleModelId: exactDef.id,
      ruleModelIdResolved: true,
    };
  }

  const cleanPrefix = (credentialPrefix ?? '').trim().replace(/^\/+|\/+$/g, '');
  const prefixSegment = `${cleanPrefix.toLowerCase()}/`;

  // Priority 2: verified prefix removal
  if (cleanPrefix.length > 0 && normalizedId.startsWith(prefixSegment)) {
    const candidateId = trimmedId.slice(cleanPrefix.length + 1);
    const normalizedCandidate = normalizeModelId(candidateId);
    const candidateDef = definitionsMap.get(normalizedCandidate);
    if (candidateDef) {
      return {
        ruleModelId: candidateDef.id,
        ruleModelIdResolved: true,
      };
    }
    // Fail closed: cannot verify prefixed candidate
    return {
      ruleModelId: trimmedId,
      ruleModelIdResolved: false,
    };
  }

  // Priority 3: runtime does not carry the prefix
  return {
    ruleModelId: trimmedId,
    ruleModelIdResolved: true,
  };
};

export const buildAccountModelRuleProjection = ({
  provider,
  runtimeModels,
  modelDefinitions,
  credentialRules,
  globalRules,
  globalRulesKnown = true,
  credentialRulesShared = false,
  credentialPrefix,
  exclusionPriority = 'merge',
  inheritsOAuthExclusions = true,
}: BuildAccountModelRuleProjectionOptions): AccountModelRuleProjection => {
  const normalizedCredentialRules = normalizeExcludedModels(credentialRules);
  const appliesGlobalRules = inheritsOAuthExclusions !== false;
  const effectiveGlobalRulesKnown = appliesGlobalRules ? globalRulesKnown : true;
  const normalizedGlobalRules =
    appliesGlobalRules && effectiveGlobalRulesKnown
      ? getGlobalRulesForProvider(provider, globalRules)
      : [];
  const credentialOverridesGlobal =
    inheritsOAuthExclusions === true &&
    exclusionPriority === 'override' &&
    normalizedCredentialRules.length > 0;
  const effectiveGlobalRules =
    !appliesGlobalRules || credentialOverridesGlobal ? [] : normalizedGlobalRules;
  const runtimeIds = new Set(
    runtimeModels.map((model) => normalizeModelId(model.id)).filter(Boolean)
  );
  const modelById = new Map<string, AuthFileModelItem>();
  const ruleIdentitiesByIdKey = new Map<string, ResolvedAccountModelRuleIdentity>();
  const orderedIds: string[] = [];

  for (const model of runtimeModels) {
    const modelId = model.id.trim();
    const idKey = normalizeModelId(modelId);
    if (!idKey) continue;
    if (!modelById.has(idKey)) {
      orderedIds.push(idKey);
      const identity = resolveAccountModelRuleIdentity({
        modelId,
        credentialPrefix,
        modelDefinitions,
      });
      ruleIdentitiesByIdKey.set(idKey, identity);
    }
    modelById.set(idKey, mergeModelItem(modelById.get(idKey), { ...model, id: modelId }));
  }

  const resolvedRuntimeRuleModelIds = new Set<string>();
  for (const idKey of orderedIds) {
    const identity = ruleIdentitiesByIdKey.get(idKey);
    if (identity?.ruleModelIdResolved) {
      resolvedRuntimeRuleModelIds.add(normalizeModelId(identity.ruleModelId));
    }
  }

  for (const def of modelDefinitions) {
    const defId = def.id.trim();
    const defIdKey = normalizeModelId(defId);
    if (!defIdKey) continue;

    if (modelById.has(defIdKey)) {
      modelById.set(defIdKey, mergeModelItem(modelById.get(defIdKey), { ...def, id: defId }));
      continue;
    }

    if (resolvedRuntimeRuleModelIds.has(defIdKey)) {
      for (const idKey of orderedIds) {
        const identity = ruleIdentitiesByIdKey.get(idKey);
        if (identity?.ruleModelIdResolved && normalizeModelId(identity.ruleModelId) === defIdKey) {
          modelById.set(idKey, mergeModelItem(modelById.get(idKey), def));
        }
      }
      continue;
    }

    if (
      findMatchingRules(defId, normalizedCredentialRules).length === 0 &&
      findMatchingRules(defId, effectiveGlobalRules).length === 0
    ) {
      continue;
    }

    orderedIds.push(defIdKey);
    modelById.set(defIdKey, { ...def, id: defId });
    ruleIdentitiesByIdKey.set(defIdKey, {
      ruleModelId: defId,
      ruleModelIdResolved: true,
    });
  }

  const equivalentRuntimeIdsByRuleId = new Map<string, string[]>();
  for (const idKey of orderedIds) {
    if (runtimeIds.has(idKey)) {
      const identity = ruleIdentitiesByIdKey.get(idKey);
      if (identity?.ruleModelIdResolved) {
        const key = normalizeModelId(identity.ruleModelId);
        const list = equivalentRuntimeIdsByRuleId.get(key) ?? [];
        const modelItem = modelById.get(idKey);
        const actualId = modelItem?.id ?? idKey;
        if (!list.includes(actualId)) {
          list.push(actualId);
        }
        equivalentRuntimeIdsByRuleId.set(key, list);
      }
    }
  }

  const rows = orderedIds.map((idKey): AccountModelRuleRow => {
    const model = modelById.get(idKey) ?? { id: idKey };
    const identity = ruleIdentitiesByIdKey.get(idKey) ?? {
      ruleModelId: model.id,
      ruleModelIdResolved: true,
    };
    const isRuntimeAvailable = runtimeIds.has(idKey);

    const equivalentRuntimeModelIds = identity.ruleModelIdResolved
      ? (equivalentRuntimeIdsByRuleId.get(normalizeModelId(identity.ruleModelId)) ?? [])
          .slice()
          .sort((a, b) => a.localeCompare(b))
      : [];

    if (!identity.ruleModelIdResolved) {
      return {
        ...model,
        runtimeAvailable: isRuntimeAvailable,
        scope: 'unknown',
        credentialPatterns: [],
        globalPatterns: [],
        hasCredentialExactRule: false,
        hasCredentialWildcardRule: false,
        ruleModelId: identity.ruleModelId,
        ruleModelIdResolved: false,
        equivalentRuntimeModelIds: [],
      };
    }

    const credentialPatterns = findMatchingRules(identity.ruleModelId, normalizedCredentialRules);
    // Global patterns overridden by a nonempty credential list (or inapplicable to API keys)
    // are not shown as effective.
    const globalPatterns = findMatchingRules(identity.ruleModelId, effectiveGlobalRules);
    const credentialExcluded = credentialPatterns.length > 0;
    const globalApplies = globalPatterns.length > 0;
    const globalEffectUnknown =
      (inheritsOAuthExclusions === 'unknown' && globalApplies) ||
      (inheritsOAuthExclusions === true &&
        exclusionPriority === 'unknown' &&
        normalizedCredentialRules.length > 0 &&
        globalApplies);
    const scope: AccountModelRuleScope = credentialExcluded
      ? credentialRulesShared
        ? globalApplies && !globalEffectUnknown
          ? 'shared-global'
          : 'shared'
        : globalApplies && !globalEffectUnknown
          ? 'both'
          : 'credential'
      : !effectiveGlobalRulesKnown || globalEffectUnknown
        ? 'unknown'
        : globalApplies
          ? 'global'
          : 'available';

    const normalizedRuleId = normalizeModelId(identity.ruleModelId);

    return {
      ...model,
      runtimeAvailable: isRuntimeAvailable,
      scope,
      credentialPatterns,
      globalPatterns,
      hasCredentialExactRule: credentialPatterns.some(
        (pattern) => !pattern.includes('*') && normalizeModelId(pattern) === normalizedRuleId
      ),
      hasCredentialWildcardRule: credentialPatterns.some((pattern) => pattern.includes('*')),
      ruleModelId: identity.ruleModelId,
      ruleModelIdResolved: true,
      equivalentRuntimeModelIds,
    };
  });

  const knownRuleModelIds = new Set(
    rows.filter((row) => row.ruleModelIdResolved).map((row) => normalizeModelId(row.ruleModelId))
  );
  const isAdvancedRule = (rule: string) =>
    rule.includes('*') || !knownRuleModelIds.has(normalizeModelId(rule));

  return {
    rows,
    credentialRules: normalizedCredentialRules,
    globalRules: normalizedGlobalRules,
    advancedCredentialRules: normalizedCredentialRules.filter(isAdvancedRule),
    advancedGlobalRules: effectiveGlobalRules.filter(isAdvancedRule),
  };
};

export const setAccountModelExactRule = (
  rules: string[],
  modelId: string,
  excluded: boolean,
  equivalentExactModelIds: string[] = []
): string[] => {
  const normalizedRules = normalizeExcludedModels(rules);
  const normalizedModelId = normalizeModelId(modelId);
  if (!normalizedModelId) return normalizedRules;

  const idsToRemove = new Set([
    normalizedModelId,
    ...equivalentExactModelIds.map(normalizeModelId).filter(Boolean),
  ]);

  const next = new Set<string>();
  for (const rule of normalizedRules) {
    if (rule.includes('*') || !idsToRemove.has(normalizeModelId(rule))) {
      next.add(rule);
    }
  }

  if (excluded) {
    next.add(normalizedModelId);
  }

  return Array.from(next).sort((left, right) => left.localeCompare(right));
};

// Apply one exact-model change without silently dropping inherited global exclusions.
// An empty credential list cannot override a nonempty global list in official CPA.
// File-based API keys (inheritsOAuthExclusions === false) never inherit or copy OAuth
// global exclusions; unprovable records ('unknown') fail closed and return null.
export const setEffectiveAccountModelExactRule = ({
  credentialRules,
  globalRules,
  exclusionPriority,
  inheritsOAuthExclusions = true,
  modelId,
  excluded,
  equivalentExactModelIds = [],
}: {
  credentialRules: string[];
  globalRules: string[];
  exclusionPriority: AccountModelExclusionPriority;
  inheritsOAuthExclusions?: AccountOAuthExclusionInheritance;
  modelId: string;
  excluded: boolean;
  equivalentExactModelIds?: string[];
}): string[] | null => {
  if (inheritsOAuthExclusions === 'unknown') {
    return null;
  }
  const existing = normalizeExcludedModels(credentialRules);
  if (inheritsOAuthExclusions === false) {
    return setAccountModelExactRule(existing, modelId, excluded, equivalentExactModelIds);
  }
  const base =
    exclusionPriority === 'override' && existing.length === 0
      ? normalizeExcludedModels(globalRules)
      : existing;
  const next = setAccountModelExactRule(base, modelId, excluded, equivalentExactModelIds);

  // An empty override would immediately inherit the global rule again.
  if (
    exclusionPriority === 'override' &&
    !excluded &&
    next.length === 0 &&
    normalizeExcludedModels(globalRules).some((rule) => matchesAccountModelRule(modelId, rule))
  ) {
    return null;
  }
  return next;
};

export const buildAccountModelRuleDiff = (
  originalRulesText: string,
  nextRulesText: string
): AccountModelRuleDiff => {
  const originalRules = parseExcludedModelsText(originalRulesText);
  const nextRules = parseExcludedModelsText(nextRulesText);
  const original = new Set(originalRules);
  const next = new Set(nextRules);
  return {
    added: nextRules.filter((rule) => !original.has(rule)),
    removed: originalRules.filter((rule) => !next.has(rule)),
    unchanged: nextRules.filter((rule) => original.has(rule)),
  };
};
