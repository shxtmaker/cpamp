import { useCallback, useEffect, useMemo, useRef, type MutableRefObject } from 'react';
import { apiClient } from '@/services/api/client';
import { sha256Hex } from '@/utils/apiKeyHash';

/**
 * Unsigned 64-bit integer serialized either as a JS safe integer
 * (`0 <= n <= Number.MAX_SAFE_INTEGER`) or as a lossless canonical base-10 string.
 */
export type WireUint64 = number | string;

export const MAX_SAFE_UINT64_NUMBER = Number.MAX_SAFE_INTEGER;
const MAX_UINT64_BIGINT = 18446744073709551615n;
const CANONICAL_UINT64_STRING_RE = /^(?:0|[1-9]\d*)$/;

export type ParsedWireUint64 =
  | {
      ok: true;
      value: WireUint64;
      canonicalStr: string;
      isSafeNumber: boolean;
    }
  | {
      ok: false;
      code: 'missing_precondition' | 'unsafe_integer_precondition' | 'invalid_precondition';
      message: string;
    };

/**
 * Parses an unsigned 64-bit precondition coming from either a numeric field and/or
 * its lossless decimal string companion (`connection_epoch` / `connection_epoch_str`,
 * `applied_rev` / `applied_rev_str`).
 *
 * - Rejects raw JS numbers exceeding `Number.MAX_SAFE_INTEGER` (or negative/non-integer).
 * - Preserves lossless decimal strings when value exceeds `Number.MAX_SAFE_INTEGER`.
 */
export function parseWireUint64(
  fieldName: string,
  numValue?: number | null,
  strValue?: string | null
): ParsedWireUint64 {
  const trimmedStr = typeof strValue === 'string' ? strValue.trim() : '';
  if (trimmedStr !== '') {
    if (!CANONICAL_UINT64_STRING_RE.test(trimmedStr)) {
      return {
        ok: false,
        code: 'invalid_precondition',
        message: `${fieldName} must be a canonical unsigned base-10 integer.`,
      };
    }
    try {
      const parsed = BigInt(trimmedStr);
      if (parsed < 0n || parsed > MAX_UINT64_BIGINT) {
        return {
          ok: false,
          code: 'invalid_precondition',
          message: `${fieldName} exceeds uint64 range.`,
        };
      }
      if (parsed <= BigInt(MAX_SAFE_UINT64_NUMBER)) {
        const safeNum = Number(parsed);
        if (
          numValue !== undefined &&
          numValue !== null &&
          (!Number.isSafeInteger(numValue) || numValue !== safeNum)
        ) {
          return {
            ok: false,
            code: 'invalid_precondition',
            message: `${fieldName} numeric and string representations disagree.`,
          };
        }
        return {
          ok: true,
          value: safeNum,
          canonicalStr: trimmedStr,
          isSafeNumber: true,
        };
      }
      return {
        ok: true,
        value: trimmedStr,
        canonicalStr: trimmedStr,
        isSafeNumber: false,
      };
    } catch {
      return {
        ok: false,
        code: 'invalid_precondition',
        message: `${fieldName} is not a valid uint64 string.`,
      };
    }
  }

  if (numValue === undefined || numValue === null) {
    return {
      ok: false,
      code: 'missing_precondition',
      message: `${fieldName} precondition is required.`,
    };
  }
  if (typeof numValue !== 'number' || !Number.isFinite(numValue) || numValue < 0 || !Number.isInteger(numValue)) {
    return {
      ok: false,
      code: 'invalid_precondition',
      message: `${fieldName} must be a non-negative integer.`,
    };
  }
  if (!Number.isSafeInteger(numValue)) {
    return {
      ok: false,
      code: 'unsafe_integer_precondition',
      message: `${fieldName} exceeds JavaScript Number.MAX_SAFE_INTEGER without a lossless string companion.`,
    };
  }
  return {
    ok: true,
    value: numValue,
    canonicalStr: String(numValue),
    isSafeNumber: true,
  };
}

/**
 * Validates that an ETag value is a single strong entity tag (`"..."`),
 * rejecting missing, wildcard (`*`), weak (`W/"..."`), comma-separated, or multiline values.
 */
export function isStrongEtag(etag: unknown): etag is string {
  if (typeof etag !== 'string') return false;
  const trimmed = etag.trim();
  if (!trimmed || trimmed === '*') return false;
  if (/^w\//i.test(trimmed)) return false;
  if (/[\r\n]/.test(trimmed)) return false;
  if (trimmed.length < 2 || !trimmed.startsWith('"') || !trimmed.endsWith('"')) {
    return false;
  }
  const inner = trimmed.slice(1, -1);
  if (!inner || inner.includes('"') || inner.includes(',')) {
    return false;
  }
  return true;
}

/**
 * Computes a one-way non-sensitive digest for a credential value so hooks and caches
 * can react to credential changes without ever storing plaintext secrets in React state or keys.
 */
export function computeCredentialFingerprint(secret?: string | null): string {
  const trimmed = String(secret ?? '').trim();
  return trimmed ? sha256Hex(trimmed) : '';
}

export function getApiClientConnectionEpochSafe(): number {
  return typeof apiClient?.getConnectionEpoch === 'function' ? apiClient.getConnectionEpoch() : 0;
}

let globalScopeGenerationSeed = 0;

function nextMonotonicGeneration(): number {
  globalScopeGenerationSeed += 1;
  return globalScopeGenerationSeed;
}

export interface MonotonicScopeGenerationState {
  /** Monotonically increasing integer for the active scope (never repeats on A->B->A). */
  scopeGeneration: number;
  /** Opaque non-sensitive key safe to store in React state/maps without leaking credentials. */
  scopeToken: string;
  /** Mutable ref holding the live generation for async await / pre-PUT / finally checks. */
  generationRef: MutableRefObject<number>;
  /** Returns true only if `capturedGeneration` is still the live generation and mounted. */
  isCurrent: (capturedGeneration: number) => boolean;
  /** Imperatively advances generation (e.g. when a new task supersedes an older one). */
  bumpGeneration: () => number;
}

/**
 * Maintains a strictly monotonic, non-sensitive generation counter across:
 * - connection switches (including A -> B -> A, which permanently invalidates the first A)
 * - credential changes (hashed via SHA-256 only for comparison, never stored in state)
 * - permission / writability revocation and restoration
 * - route / session key changes
 * - component unmount
 */
export function useMonotonicScopeGeneration(
  scopeParts: readonly unknown[],
  secretForFingerprint?: string
): MonotonicScopeGenerationState {
  const clientEpoch = getApiClientConnectionEpochSafe();
  const credentialFingerprint = computeCredentialFingerprint(secretForFingerprint);
  const signature = JSON.stringify([...scopeParts, clientEpoch, credentialFingerprint]);

  // Each distinct signature change allocates a brand-new strictly increasing generation ID
  // via useMemo (pure w.r.t. React ref rules; never repeats even on A -> B -> A).
  const scopeGeneration = useMemo(() => {
    void signature;
    return nextMonotonicGeneration();
  }, [signature]);

  const generationRef = useRef<number>(scopeGeneration);
  const mountedRef = useRef<boolean>(true);

  useEffect(() => {
    generationRef.current = scopeGeneration;
  }, [scopeGeneration]);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      generationRef.current = nextMonotonicGeneration();
    };
  }, []);

  const isCurrent = useCallback(
    (capturedGeneration: number) =>
      mountedRef.current && generationRef.current === capturedGeneration,
    []
  );

  const bumpGeneration = useCallback(() => {
    const next = nextMonotonicGeneration();
    generationRef.current = next;
    return next;
  }, []);

  return {
    scopeGeneration,
    scopeToken: `gen:${scopeGeneration}`,
    generationRef,
    isCurrent,
    bumpGeneration,
  };
}
