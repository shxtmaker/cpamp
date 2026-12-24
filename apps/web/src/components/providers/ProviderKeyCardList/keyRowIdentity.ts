import type { OpenAIFormApiKeyEntry } from '../types';
import { preservePersistedOpenAIKeyEntry } from '@/utils/openAIKeyEntries';

const OPENAI_KEY_ROW_ID_SYMBOL = Symbol('openai-key-row-id');

type OpenAIKeyRowIdCarrier = {
  [OPENAI_KEY_ROW_ID_SYMBOL]?: string;
};

let rowIdCounter = 0;

function nextClientRowId(): string {
  rowIdCounter += 1;
  return `key-row-${rowIdCounter}`;
}

/**
 * Returns the stable client-side rowId for a draft API key entry,
 * assigning one non-enumerably if it does not yet exist.
 * Never depends on array index.
 */
export function ensureOpenAIKeyRowId(entry: object): string {
  const carrier = entry as OpenAIKeyRowIdCarrier;
  if (typeof carrier[OPENAI_KEY_ROW_ID_SYMBOL] === 'string' && carrier[OPENAI_KEY_ROW_ID_SYMBOL]) {
    return carrier[OPENAI_KEY_ROW_ID_SYMBOL];
  }
  const assigned = nextClientRowId();
  Object.defineProperty(entry, OPENAI_KEY_ROW_ID_SYMBOL, {
    configurable: true,
    enumerable: false,
    writable: true,
    value: assigned,
  });
  return assigned;
}

/**
 * Copies the stable client-side rowId from `source` onto `target` so
 * in-place field edits retain row identity across immutable state updates.
 */
export function preserveOpenAIKeyRowId<T extends object>(source: object, target: T): T {
  const rowId = ensureOpenAIKeyRowId(source);
  Object.defineProperty(target, OPENAI_KEY_ROW_ID_SYMBOL, {
    configurable: true,
    enumerable: false,
    writable: true,
    value: rowId,
  });
  return target;
}

/**
 * Helper combining persisted OpenAI key entry metadata and stable rowId preservation.
 */
export function preserveOpenAIKeyDraftIdentity<T extends object>(source: object, target: T): T {
  return preserveOpenAIKeyRowId(source, preservePersistedOpenAIKeyEntry(source, target));
}

/**
 * Computes a deterministic non-reversible fingerprint for a key string.
 * Never exposes the raw secret in state keys or test/reveal tokens.
 */
export function computeKeyDigest(apiKey: string): string {
  const normalized = String(apiKey ?? '').trim();
  if (!normalized) return 'empty';
  let hash = 0x811c9dc5;
  for (let i = 0; i < normalized.length; i += 1) {
    hash ^= normalized.charCodeAt(i);
    hash = Math.imul(hash, 0x01000193);
  }
  const unsignedHex = (hash >>> 0).toString(16).padStart(8, '0');
  return `fnv1a_${unsignedHex}_${normalized.length}`;
}

/**
 * Composite identity token binding single-key test status and plaintext reveal state
 * to `rowId + keyDigest + proxyUrl`.
 */
export function buildKeyBindingToken(
  rowId: string,
  entry: Pick<OpenAIFormApiKeyEntry, 'apiKey' | 'proxyUrl'>
): string {
  const keyDigest = computeKeyDigest(entry.apiKey ?? '');
  const proxyUrl = String(entry.proxyUrl ?? '').trim();
  return `${rowId}::${keyDigest}::${proxyUrl}`;
}

export const FORBIDDEN_KEY_HEADER_NAMES: ReadonlySet<string> = new Set([
  'authorization',
  'host',
  'cookie',
  'content-length',
  'transfer-encoding',
  'proxy-authorization',
  'connection',
]);

export function isForbiddenKeyHeader(headerName: string): boolean {
  return FORBIDDEN_KEY_HEADER_NAMES.has(headerName.trim().toLowerCase());
}

export function findForbiddenKeyHeaders(headers?: Record<string, string>): string[] {
  if (!headers) return [];
  return Object.keys(headers)
    .map((key) => key.trim())
    .filter((key) => key && isForbiddenKeyHeader(key));
}

/**
 * Case-insensitively overlays per-key business headers on top of provider-level headers
 * while stripping forbidden controlled headers.
 */
export function mergePerKeyHeaders(
  providerHeaders: Record<string, string>,
  keyHeaders?: Record<string, string>
): Record<string, string> {
  const merged: Record<string, string> = { ...providerHeaders };
  if (!keyHeaders) return merged;

  const existingLowerToKey = new Map<string, string>();
  Object.keys(merged).forEach((key) => {
    existingLowerToKey.set(key.toLowerCase(), key);
  });

  Object.entries(keyHeaders).forEach(([rawKey, rawValue]) => {
    const key = rawKey.trim();
    const value = String(rawValue ?? '').trim();
    if (!key || !value || isForbiddenKeyHeader(key)) return;
    const lower = key.toLowerCase();
    const existingKey = existingLowerToKey.get(lower);
    if (existingKey && existingKey !== key) {
      delete merged[existingKey];
    }
    merged[key] = value;
    existingLowerToKey.set(lower, key);
  });

  return merged;
}
