import { describe, expect, it } from 'vitest';
import { resolveSavedProviderIndex } from './providerStagedSave';

const runUnfixedBaseline =
  (
    globalThis as { process?: { env?: Record<string, string | undefined> } }
  ).process?.env?.CPAMP_RUN_UNFIXED_BASELINE === '1';

const itBaseline = runUnfixedBaseline ? it : it.skip;

/**
 * Faithful Vitest conversion of baseline/identity.cjs reproducing V01:
 * When the requested staticId ('A') is absent after read-back, resolveSavedProviderIndex
 * must return null rather than falling back to previousEditIndex or the last list entry.
 *
 * Pending Stage 5 fix; run with CPAMP_RUN_UNFIXED_BASELINE=1 to verify baseline defect reproduction.
 */
describe('providerStagedSave baseline negative regression (V01)', () => {
  itBaseline(
    'V01: resolveSavedProviderIndex never mis-selects a neighbor row when staticId is missing',
    () => {
      const cases: ReadonlyArray<readonly [readonly string[], number | null]> = [
        [['B', 'A'], 0],
        [['B'], 0],
        [['B'], null],
        [[], 0],
      ];

      for (const [list, index] of cases) {
        const rows = list.map((id) => ({ id }));
        const result = resolveSavedProviderIndex(rows, {
          staticId: 'A',
          previousEditIndex: index,
          matchFallback: () => false,
        });
        const selected = result !== null ? (rows[result]?.id ?? null) : null;
        const expected = list.includes('A') ? 'A' : null;
        expect(selected, JSON.stringify({ requested: 'A', list, index, result, selected })).toBe(
          expected
        );
      }
    }
  );
});
