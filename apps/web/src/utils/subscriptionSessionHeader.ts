import type { HeaderEntry } from '@/utils/headers';

export const SUBSCRIPTION_SESSION_HEADERS_CAPABILITY = 'subscription_session_headers_v1' as const;

export type SubscriptionSessionProvider = 'opencode' | 'commandcode';

export const HEADER_OPENCODE_SESSION = 'x-opencode-session' as const;
export const HEADER_COMMANDCODE_SESSION = 'CommandCode-Session-Id' as const;

export interface SubscriptionTargetMatch {
  provider: SubscriptionSessionProvider;
  headerName: string;
}

export interface SubscriptionHeaderValidationResult {
  valid: boolean;
  normalized: string;
}

export type SubscriptionHeaderOverrideState = 'auto' | 'static' | 'dynamic' | 'invalid';

export interface SubscriptionHeaderValueClassification {
  state: Exclude<SubscriptionHeaderOverrideState, 'auto'>;
  usesCpaSessionId: boolean;
}

export interface SubscriptionKeyHeaderState {
  /** 1-based key index for UI annotation (e.g. #1, #2). */
  keyIndex: number;
  source: 'key' | 'provider' | 'auto';
  state: SubscriptionHeaderOverrideState;
  headerKey?: string;
  rawValue?: string;
  usesCpaSessionId: boolean;
}

export interface SubscriptionSessionHeaderStatus {
  target: SubscriptionTargetMatch;
  /** Highest-severity effective state across provider and active per-key overrides. */
  state: SubscriptionHeaderOverrideState;
  providerState: SubscriptionHeaderOverrideState;
  providerHeaderKey?: string;
  providerRawValue?: string;
  keyStates: SubscriptionKeyHeaderState[];
  invalidKeyIndexes: number[];
  dynamicKeyIndexes: number[];
  staticKeyIndexes: number[];
  hasPerKeyOverride: boolean;
  usesCpaSessionId: boolean;
}

export interface ResolveSubscriptionSessionHeaderStatusInput {
  baseUrl?: string | null;
  providerHeaders?: HeaderEntry[] | Record<string, string | undefined | null> | null;
  apiKeyEntries?: ReadonlyArray<{ headers?: Record<string, string> | null }> | null;
  /** Whether per-key headers are active (`key_headers_v1`). Defaults to true when apiKeyEntries are supplied. */
  includeKeyHeaders?: boolean;
}

export interface PreparedConnectivityProbe {
  probeId: string;
  sessionProbe: true;
  headers: Record<string, string>;
  target: SubscriptionTargetMatch | null;
  injectedSessionHeader: boolean;
}

const ALLOWED_SCHEMES = new Set(['http:', 'https:', 'ws:', 'wss:']);
const OPENCODE_EXCLUDED_SEGMENTS = new Set([
  'models',
  'embeddings',
  'images',
  'usage',
  'status',
  'billing',
  'credits',
]);
const BLACKLISTED_HEADER_VALUES = new Set([
  'null',
  'undefined',
  'none',
  'nil',
  '[object object]',
]);

const CPA_SESSION_ID_VAR = '$CPA-SESSION-ID';
const CPA_SESSION_ID_VAR_REGEX = /\$CPA-SESSION-ID/gi;
const CPA_TOKEN_PLACEHOLDER = '$TOKEN$';

const SHA256_K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]);

function encodeUtf8(input: string): Uint8Array {
  if (typeof TextEncoder !== 'undefined') {
    return new TextEncoder().encode(input);
  }
  const bytes: number[] = [];
  for (let i = 0; i < input.length; i += 1) {
    let codePoint = input.charCodeAt(i);
    if (codePoint >= 0xd800 && codePoint <= 0xdbff && i + 1 < input.length) {
      const next = input.charCodeAt(i + 1);
      if (next >= 0xdc00 && next <= 0xdfff) {
        codePoint = 0x10000 + ((codePoint - 0xd800) << 10) + (next - 0xdc00);
        i += 1;
      }
    }
    if (codePoint < 0x80) {
      bytes.push(codePoint);
    } else if (codePoint < 0x800) {
      bytes.push(0xc0 | (codePoint >> 6), 0x80 | (codePoint & 0x3f));
    } else if (codePoint < 0x10000) {
      bytes.push(
        0xe0 | (codePoint >> 12),
        0x80 | ((codePoint >> 6) & 0x3f),
        0x80 | (codePoint & 0x3f)
      );
    } else {
      bytes.push(
        0xf0 | (codePoint >> 18),
        0x80 | ((codePoint >> 12) & 0x3f),
        0x80 | ((codePoint >> 6) & 0x3f),
        0x80 | (codePoint & 0x3f)
      );
    }
  }
  return Uint8Array.from(bytes);
}

/**
 * Synchronous FIPS 180-4 SHA-256 used for deterministic probe session header derivation
 * across browser and Vitest runtimes without async SubtleCrypto or Node-only imports.
 */
function sha256Bytes(input: string): Uint8Array {
  const data = encodeUtf8(input);
  const bitLenHi = Math.floor((data.length * 8) / 0x100000000);
  const bitLenLo = (data.length * 8) >>> 0;
  const paddedLen = Math.ceil((data.length + 9) / 64) * 64;
  const padded = new Uint8Array(paddedLen);
  padded.set(data);
  padded[data.length] = 0x80;
  const view = new DataView(padded.buffer);
  view.setUint32(paddedLen - 8, bitLenHi, false);
  view.setUint32(paddedLen - 4, bitLenLo, false);

  let h0 = 0x6a09e667;
  let h1 = 0xbb67ae85;
  let h2 = 0x3c6ef372;
  let h3 = 0xa54ff53a;
  let h4 = 0x510e527f;
  let h5 = 0x9b05688c;
  let h6 = 0x1f83d9ab;
  let h7 = 0x5be0cd19;

  const w = new Uint32Array(64);
  for (let offset = 0; offset < paddedLen; offset += 64) {
    for (let i = 0; i < 16; i += 1) {
      w[i] = view.getUint32(offset + i * 4, false);
    }
    for (let i = 16; i < 64; i += 1) {
      const s0 =
        ((w[i - 15] >>> 7) | (w[i - 15] << 25)) ^
        ((w[i - 15] >>> 18) | (w[i - 15] << 14)) ^
        (w[i - 15] >>> 3);
      const s1 =
        ((w[i - 2] >>> 17) | (w[i - 2] << 15)) ^
        ((w[i - 2] >>> 19) | (w[i - 2] << 13)) ^
        (w[i - 2] >>> 10);
      w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
    }

    let a = h0;
    let b = h1;
    let c = h2;
    let d = h3;
    let e = h4;
    let f = h5;
    let g = h6;
    let h = h7;

    for (let i = 0; i < 64; i += 1) {
      const s1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
      const ch = (e & f) ^ (~e & g);
      const temp1 = (h + s1 + ch + SHA256_K[i] + w[i]) >>> 0;
      const s0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
      const maj = (a & b) ^ (a & c) ^ (b & c);
      const temp2 = (s0 + maj) >>> 0;

      h = g;
      g = f;
      f = e;
      e = (d + temp1) >>> 0;
      d = c;
      c = b;
      b = a;
      a = (temp1 + temp2) >>> 0;
    }

    h0 = (h0 + a) >>> 0;
    h1 = (h1 + b) >>> 0;
    h2 = (h2 + c) >>> 0;
    h3 = (h3 + d) >>> 0;
    h4 = (h4 + e) >>> 0;
    h5 = (h5 + f) >>> 0;
    h6 = (h6 + g) >>> 0;
    h7 = (h7 + h) >>> 0;
  }

  const digest = new Uint8Array(32);
  const digestView = new DataView(digest.buffer);
  digestView.setUint32(0, h0, false);
  digestView.setUint32(4, h1, false);
  digestView.setUint32(8, h2, false);
  digestView.setUint32(12, h3, false);
  digestView.setUint32(16, h4, false);
  digestView.setUint32(20, h5, false);
  digestView.setUint32(24, h6, false);
  digestView.setUint32(28, h7, false);
  return digest;
}

function bytesToHex(bytes: Uint8Array): string {
  let out = '';
  for (let i = 0; i < bytes.length; i += 1) {
    out += bytes[i].toString(16).padStart(2, '0');
  }
  return out;
}

export function hasSubscriptionSessionHeadersCapability(
  source:
    | ReadonlySet<string>
    | readonly string[]
    | { capabilities?: readonly string[] | ReadonlySet<string> | null }
    | null
    | undefined
): boolean {
  if (!source) return false;
  if (source instanceof Set) {
    return (source as ReadonlySet<string>).has(SUBSCRIPTION_SESSION_HEADERS_CAPABILITY);
  }
  if (Array.isArray(source)) {
    return source.includes(SUBSCRIPTION_SESSION_HEADERS_CAPABILITY);
  }
  const caps = (source as { capabilities?: readonly string[] | ReadonlySet<string> | null })
    .capabilities;
  if (!caps) return false;
  if (caps instanceof Set) {
    return (caps as ReadonlySet<string>).has(SUBSCRIPTION_SESSION_HEADERS_CAPABILITY);
  }
  return Array.isArray(caps) && caps.includes(SUBSCRIPTION_SESSION_HEADERS_CAPABILITY);
}

/**
 * Splits and resolves "." and ".." path segments identically to Go's cleanPathSegments
 * while rejecting any ".." traversal above root.
 */
function cleanPathSegments(rawPath: string): string[] | null {
  if (!rawPath || rawPath === '/') {
    return [];
  }
  const parts = rawPath.split('/');
  const out: string[] = [];
  for (const part of parts) {
    if (part === '' || part === '.') {
      continue;
    }
    if (part === '..') {
      if (out.length === 0) {
        return null;
      }
      out.pop();
      continue;
    }
    out.push(part);
  }
  return out;
}

function extractRawPathFromUrl(trimmedUrl: string): string | null {
  const schemeSep = trimmedUrl.indexOf('://');
  if (schemeSep < 0) return null;
  const afterScheme = trimmedUrl.slice(schemeSep + 3);
  let authorityEnd = afterScheme.length;
  for (let i = 0; i < afterScheme.length; i += 1) {
    const ch = afterScheme[i];
    if (ch === '\\') {
      return null;
    }
    if (ch === '/' || ch === '?' || ch === '#') {
      authorityEnd = i;
      break;
    }
  }
  const rest = afterScheme.slice(authorityEnd);
  if (!rest || rest[0] !== '/') {
    return '';
  }
  const queryOrHash = rest.search(/[?#]/);
  const rawPath = queryOrHash >= 0 ? rest.slice(0, queryOrHash) : rest;
  if (rawPath.includes('\\')) {
    return null;
  }
  return rawPath;
}

function normalizeHostAndSegments(
  rawUrl: string | null | undefined
): { host: string; segments: string[] } | null {
  const trimmed = String(rawUrl ?? '').trim();
  if (!trimmed) return null;

  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    return null;
  }

  if (!ALLOWED_SCHEMES.has(parsed.protocol.toLowerCase())) {
    return null;
  }
  const host = parsed.hostname.toLowerCase().trim();
  if (!host) {
    return null;
  }

  const rawPath = extractRawPathFromUrl(trimmed);
  if (rawPath === null) {
    return null;
  }
  const segments = cleanPathSegments(rawPath);
  if (segments === null) {
    return null;
  }

  return { host, segments };
}

function isOpenCodeExcludedSegment(seg: string): boolean {
  const lower = seg.toLowerCase();
  return OPENCODE_EXCLUDED_SEGMENTS.has(lower) || lower.startsWith('systemone');
}

function matchOpenCodePrefix(segs: readonly string[]): number {
  if (segs.length >= 2 && segs[0] === 'inference' && segs[1] === 'go') {
    return 2;
  }
  if (segs.length >= 2 && segs[0] === 'zen' && segs[1] === 'go') {
    return 2;
  }
  if (segs.length >= 1 && segs[0] === 'zen') {
    return 1;
  }
  return -1;
}

function matchInferenceTail(segs: readonly string[]): number {
  const n = segs.length;
  if (n >= 2 && segs[n - 2] === 'chat' && segs[n - 1] === 'completions') {
    return 2;
  }
  if (n >= 2 && segs[n - 2] === 'responses' && segs[n - 1] === 'compact') {
    return 2;
  }
  if (n >= 1 && (segs[n - 1] === 'responses' || segs[n - 1] === 'messages')) {
    return 1;
  }
  return 0;
}

function isValidOpenCodeMiddleSegments(mid: readonly string[]): boolean {
  if (mid.length === 0) return true;
  if (mid.length === 1) {
    return mid[0] === 'v1' || mid[0] === 'openai' || mid[0] === 'anthropic';
  }
  if (mid.length === 2) {
    return (mid[0] === 'openai' || mid[0] === 'anthropic') && mid[1] === 'v1';
  }
  return false;
}

function isOpenCodeBaseSegments(segs: readonly string[]): boolean {
  const prefixLen = matchOpenCodePrefix(segs);
  if (prefixLen < 0) return false;
  const rest = segs.slice(prefixLen);
  for (const seg of rest) {
    if (isOpenCodeExcludedSegment(seg)) {
      return false;
    }
  }
  const tailLen = matchInferenceTail(rest);
  if (tailLen > 0) {
    return isValidOpenCodeMiddleSegments(rest.slice(0, rest.length - tailLen));
  }
  return isValidOpenCodeMiddleSegments(rest);
}

function isOpenCodeInferenceSegments(segs: readonly string[]): boolean {
  const prefixLen = matchOpenCodePrefix(segs);
  if (prefixLen < 0) return false;
  const rest = segs.slice(prefixLen);
  for (const seg of rest) {
    if (isOpenCodeExcludedSegment(seg)) {
      return false;
    }
  }
  const tailLen = matchInferenceTail(rest);
  if (tailLen === 0) return false;
  return isValidOpenCodeMiddleSegments(rest.slice(0, rest.length - tailLen));
}

function isCommandCodeInferenceSegments(segs: readonly string[]): boolean {
  let rest: readonly string[];
  if (segs.length > 2 && segs[0] === 'provider' && segs[1] === 'v1') {
    rest = segs.slice(2);
  } else if (segs.length > 1 && segs[0] === 'v1') {
    rest = segs.slice(1);
  } else {
    return false;
  }
  const tailLen = matchInferenceTail(rest);
  return tailLen > 0 && tailLen === rest.length;
}

function isCommandCodeBaseSegments(segs: readonly string[]): boolean {
  if (segs.length === 0) return true;
  if (segs.length === 1) {
    return segs[0] === 'provider' || segs[0] === 'v1';
  }
  if (segs.length === 2 && segs[0] === 'provider' && segs[1] === 'v1') {
    return true;
  }
  return isCommandCodeInferenceSegments(segs);
}

/**
 * Matches configured provider base URLs belonging to OpenCode or CommandCode
 * (used for provider form/card session-header adaptation notices).
 */
export function matchSubscriptionBaseUrl(
  baseUrl: string | null | undefined
): SubscriptionTargetMatch | null {
  const normalized = normalizeHostAndSegments(baseUrl);
  if (!normalized) return null;

  if (normalized.host === 'opencode.ai') {
    if (!isOpenCodeBaseSegments(normalized.segments)) return null;
    return {
      provider: 'opencode',
      headerName: HEADER_OPENCODE_SESSION,
    };
  }
  if (normalized.host === 'api.commandcode.ai') {
    if (!isCommandCodeBaseSegments(normalized.segments)) return null;
    return {
      provider: 'commandcode',
      headerName: HEADER_COMMANDCODE_SESSION,
    };
  }
  return null;
}

/**
 * Matches final outbound inference session endpoints requiring x-opencode-session
 * or CommandCode-Session-Id (used for connectivity probe adaptation).
 */
export function matchSubscriptionInferenceEndpoint(
  url: string | null | undefined
): SubscriptionTargetMatch | null {
  const normalized = normalizeHostAndSegments(url);
  if (!normalized) return null;

  if (normalized.host === 'opencode.ai') {
    if (!isOpenCodeInferenceSegments(normalized.segments)) return null;
    return {
      provider: 'opencode',
      headerName: HEADER_OPENCODE_SESSION,
    };
  }
  if (normalized.host === 'api.commandcode.ai') {
    if (!isCommandCodeInferenceSegments(normalized.segments)) return null;
    return {
      provider: 'commandcode',
      headerName: HEADER_COMMANDCODE_SESSION,
    };
  }
  return null;
}

function hasOnlyPrintableAscii(value: string): boolean {
  for (let i = 0; i < value.length; i += 1) {
    const code = value.charCodeAt(i);
    if (code < 0x20 || code > 0x7e) {
      return false;
    }
  }
  return true;
}

/**
 * Validates an explicit subscription session header value against the shared CPA rules:
 * trimmed length 1..256, printable ASCII 0x20..0x7E only, non-blacklisted literal,
 * and no leading "$" unexpanded variable prefix.
 */
export function validateSubscriptionHeaderValue(
  val: string | null | undefined
): SubscriptionHeaderValidationResult {
  const trimmed = String(val ?? '').trim();
  if (trimmed.length < 1 || trimmed.length > 256) {
    return { valid: false, normalized: '' };
  }
  if (trimmed.charCodeAt(0) === 0x24) {
    return { valid: false, normalized: '' };
  }
  if (!hasOnlyPrintableAscii(trimmed)) {
    return { valid: false, normalized: '' };
  }
  if (BLACKLISTED_HEADER_VALUES.has(trimmed.toLowerCase())) {
    return { valid: false, normalized: '' };
  }
  return { valid: true, normalized: trimmed };
}

/**
 * Classifies an explicitly configured target session header value into static override,
 * dynamic variable override ($CPA-SESSION-ID or $<Header>), or invalid value.
 */
export function classifySubscriptionHeaderRawValue(
  rawValue: string | null | undefined
): SubscriptionHeaderValueClassification {
  const trimmed = String(rawValue ?? '').trim();
  if (!trimmed || !hasOnlyPrintableAscii(trimmed)) {
    return { state: 'invalid', usesCpaSessionId: false };
  }

  const containsCpaSessionId = trimmed.toUpperCase().includes(CPA_SESSION_ID_VAR);
  if (containsCpaSessionId) {
    return { state: 'dynamic', usesCpaSessionId: true };
  }

  if (trimmed.startsWith('$')) {
    const varName = trimmed.slice(1).trim();
    if (!varName) {
      return { state: 'invalid', usesCpaSessionId: false };
    }
    return {
      state: 'dynamic',
      usesCpaSessionId: varName.toUpperCase() === 'CPA-SESSION-ID',
    };
  }

  const validation = validateSubscriptionHeaderValue(trimmed);
  if (!validation.valid) {
    return { state: 'invalid', usesCpaSessionId: false };
  }
  return { state: 'static', usesCpaSessionId: false };
}

function findHeaderEntryCaseInsensitive(
  headers: HeaderEntry[] | Record<string, string | undefined | null> | null | undefined,
  targetHeaderName: string
): { found: boolean; headerKey?: string; rawValue?: string } {
  if (!headers) return { found: false };
  const targetLower = targetHeaderName.toLowerCase();

  if (Array.isArray(headers)) {
    let matched: { headerKey: string; rawValue: string } | null = null;
    for (const entry of headers) {
      const key = String(entry?.key ?? '').trim();
      if (!key) continue;
      if (key.toLowerCase() === targetLower) {
        matched = { headerKey: key, rawValue: String(entry?.value ?? '') };
      }
    }
    return matched ? { found: true, ...matched } : { found: false };
  }

  let matched: { headerKey: string; rawValue: string } | null = null;
  for (const [rawKey, rawValue] of Object.entries(headers)) {
    const key = rawKey.trim();
    if (!key || rawValue === undefined || rawValue === null) continue;
    if (key.toLowerCase() === targetLower) {
      matched = { headerKey: key, rawValue: String(rawValue) };
    }
  }
  return matched ? { found: true, ...matched } : { found: false };
}

const OVERRIDE_STATE_SEVERITY: Record<SubscriptionHeaderOverrideState, number> = {
  auto: 0,
  static: 1,
  dynamic: 2,
  invalid: 3,
};

/**
 * Computes the effective 4-state subscription session header status across provider-level
 * headers and optional per-key headers (case-insensitive merge matching CPA runtime semantics).
 */
export function resolveSubscriptionSessionHeaderStatus(
  input: ResolveSubscriptionSessionHeaderStatusInput
): SubscriptionSessionHeaderStatus | null {
  const target = matchSubscriptionBaseUrl(input.baseUrl);
  if (!target) return null;

  const providerMatch = findHeaderEntryCaseInsensitive(input.providerHeaders, target.headerName);
  let providerState: SubscriptionHeaderOverrideState = 'auto';
  let providerUsesCpaSessionId = false;

  if (providerMatch.found) {
    const classified = classifySubscriptionHeaderRawValue(providerMatch.rawValue);
    providerState = classified.state;
    providerUsesCpaSessionId = classified.usesCpaSessionId;
  }

  const keyEntries = input.apiKeyEntries ?? [];
  const evaluateKeyHeaders = input.includeKeyHeaders !== false && keyEntries.length > 0;

  if (!evaluateKeyHeaders) {
    return {
      target,
      state: providerState,
      providerState,
      providerHeaderKey: providerMatch.headerKey,
      providerRawValue: providerMatch.rawValue,
      keyStates: [],
      invalidKeyIndexes: [],
      dynamicKeyIndexes: [],
      staticKeyIndexes: [],
      hasPerKeyOverride: false,
      usesCpaSessionId: providerUsesCpaSessionId,
    };
  }

  const keyStates: SubscriptionKeyHeaderState[] = keyEntries.map((entry, idx) => {
    const keyMatch = findHeaderEntryCaseInsensitive(entry?.headers, target.headerName);
    if (keyMatch.found) {
      const classified = classifySubscriptionHeaderRawValue(keyMatch.rawValue);
      return {
        keyIndex: idx + 1,
        source: 'key',
        state: classified.state,
        headerKey: keyMatch.headerKey,
        rawValue: keyMatch.rawValue,
        usesCpaSessionId: classified.usesCpaSessionId,
      };
    }
    return {
      keyIndex: idx + 1,
      source: providerMatch.found ? 'provider' : 'auto',
      state: providerState,
      headerKey: providerMatch.headerKey,
      rawValue: providerMatch.rawValue,
      usesCpaSessionId: providerUsesCpaSessionId,
    };
  });

  const invalidKeyIndexes = keyStates
    .filter((item) => item.state === 'invalid')
    .map((item) => item.keyIndex);
  const dynamicKeyIndexes = keyStates
    .filter((item) => item.state === 'dynamic')
    .map((item) => item.keyIndex);
  const staticKeyIndexes = keyStates
    .filter((item) => item.state === 'static')
    .map((item) => item.keyIndex);

  let overallState: SubscriptionHeaderOverrideState = 'auto';
  for (const item of keyStates) {
    if (OVERRIDE_STATE_SEVERITY[item.state] > OVERRIDE_STATE_SEVERITY[overallState]) {
      overallState = item.state;
    }
  }

  const hasPerKeyOverride = keyStates.some((item) => item.source === 'key');
  const usesCpaSessionId = keyStates.some((item) => item.usesCpaSessionId);

  return {
    target,
    state: overallState,
    providerState,
    providerHeaderKey: providerMatch.headerKey,
    providerRawValue: providerMatch.rawValue,
    keyStates,
    invalidKeyIndexes,
    dynamicKeyIndexes,
    staticKeyIndexes,
    hasPerKeyOverride,
    usesCpaSessionId,
  };
}

/**
 * Deterministically derives a provider-formatted session header value matching CPA's
 * sdk/cliproxy/subheader DeriveSubscriptionHeaderValue format:
 * - OpenCode:    "ses_" + 26 lowercase hex chars (implementation choice pending upstream verification)
 * - CommandCode: RFC 4122 deterministic UUIDv4 lowercase string
 */
export function deriveSubscriptionHeaderValue(
  provider: SubscriptionSessionProvider,
  credentialScope: string,
  seed: string
): string {
  const scope = String(credentialScope ?? '').trim() || 'auth:anonymous';
  const cleanSeed = String(seed ?? '').trim() || 'seed:empty';
  const sum = sha256Bytes(`cpa-sub-session-v1\u0000${provider}\u0000${scope}\u0000${cleanSeed}`);

  if (provider === 'opencode') {
    return `ses_${bytesToHex(sum.subarray(0, 13))}`;
  }

  const u = sum.slice(0, 16);
  u[6] = (u[6] & 0x0f) | 0x40; // RFC 4122 version 4
  u[8] = (u[8] & 0x3f) | 0x80; // RFC 4122 variant 10
  const hex = bytesToHex(u);
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20, 32)}`;
}

export function createConnectivityProbeId(): string {
  if (typeof globalThis.crypto !== 'undefined') {
    if (typeof globalThis.crypto.randomUUID === 'function') {
      return globalThis.crypto.randomUUID();
    }
    if (typeof globalThis.crypto.getRandomValues === 'function') {
      const bytes = new Uint8Array(16);
      globalThis.crypto.getRandomValues(bytes);
      return bytesToHex(bytes);
    }
  }
  return `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

function replaceCpaSessionIdVar(value: string, replacement: string): string {
  return value.replace(CPA_SESSION_ID_VAR_REGEX, replacement);
}

/**
 * Prepares a dual-stack connectivity probe request for both v8 `/requests/api-call`
 * (`session_probe: true, probe_id`) and legacy `/v0/management/api-call` fallback:
 * 1. Never mutates caller's headers object.
 * 2. Pre-expands `$CPA-SESSION-ID` (case-insensitive) to `probe-${probeId}` and omits
 *    other unresolvable `$VAR` templates while preserving `$TOKEN$` and normal headers.
 * 3. When `endpoint` matches a subscription inference endpoint and the user did NOT
 *    explicitly configure the target session header, injects a deterministic formatted
 *    probe session header derived from `probeId`.
 */
export function prepareProviderConnectivityProbe(
  endpoint: string,
  headers?: Record<string, string> | null,
  probeId?: string
): PreparedConnectivityProbe {
  const resolvedProbeId = String(probeId ?? '').trim() || createConnectivityProbeId();
  const target = matchSubscriptionInferenceEndpoint(endpoint);
  const targetLower = target ? target.headerName.toLowerCase() : '';
  const probeExpandedSessionValue = `probe-${resolvedProbeId}`;

  let userConfiguredTargetHeader = false;
  const preparedHeaders: Record<string, string> = {};

  if (headers) {
    for (const [rawKey, rawValue] of Object.entries(headers)) {
      const key = rawKey.trim();
      if (!key || rawValue === undefined || rawValue === null) continue;
      const value = String(rawValue);
      const trimmed = value.trim();

      if (targetLower && key.toLowerCase() === targetLower && trimmed !== '') {
        userConfiguredTargetHeader = true;
      }

      if (trimmed.toUpperCase().includes(CPA_SESSION_ID_VAR)) {
        preparedHeaders[key] = replaceCpaSessionIdVar(trimmed, probeExpandedSessionValue);
        continue;
      }

      if (trimmed.startsWith('$') && !trimmed.includes(CPA_TOKEN_PLACEHOLDER)) {
        // Omit unresolvable $VAR header templates in probe context without touching $TOKEN$.
        continue;
      }

      preparedHeaders[key] = value;
    }
  }

  let injectedSessionHeader = false;
  if (target && !userConfiguredTargetHeader) {
    preparedHeaders[target.headerName] = deriveSubscriptionHeaderValue(
      target.provider,
      'cpamp-probe',
      `probe:${resolvedProbeId}`
    );
    injectedSessionHeader = true;
  }

  return {
    probeId: resolvedProbeId,
    sessionProbe: true,
    headers: preparedHeaders,
    target,
    injectedSessionHeader,
  };
}
