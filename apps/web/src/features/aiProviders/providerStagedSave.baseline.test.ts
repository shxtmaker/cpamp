import { describe, expect, it } from 'vitest';
import {
  resolveSavedProviderIndex,
  verifySavedProviderReadback,
} from './providerStagedSave';

/**
 * Permanent V01 regression (promoted from T0 baseline/identity.cjs):
 * When the requested staticId ('A') is absent, empty, or duplicated after read-back,
 * resolveSavedProviderIndex MUST return null and verifySavedProviderReadback MUST reject
 * rather than falling back to previousEditIndex, signature matching, or the last row.
 */
describe('providerStagedSave V01 strict identity regression', () => {
  it('V01: resolveSavedProviderIndex never mis-selects a neighbor row when staticId is missing or duplicated', () => {
    const cases: ReadonlyArray<readonly [readonly string[], string | null]> = [
      [['B', 'A'], 'A'],
      [['B'], null],
      [[], null],
      [['A', 'A'], null],
      [['B', 'A', 'A'], null],
    ];

    for (const [list, expected] of cases) {
      const rows = list.map((id) => ({ id }));
      const result = resolveSavedProviderIndex(rows, { staticId: 'A' });
      const selected = result !== null ? (rows[result]?.id ?? null) : null;
      expect(selected, JSON.stringify({ requested: 'A', list, result, selected })).toBe(expected);
    }

    expect(verifySavedProviderReadback([{ id: 'B' }], 'A')).toEqual({ status: 'missing' });
    expect(verifySavedProviderReadback([{ id: 'A' }, { id: 'A' }], 'A')).toEqual({
      status: 'duplicate',
      matchCount: 2,
    });
    expect(verifySavedProviderReadback([], 'A')).toEqual({ status: 'missing' });
    expect(verifySavedProviderReadback([{ id: 'B' }, { id: 'A' }], 'A')).toEqual({
      status: 'verified',
      index: 1,
      item: { id: 'A' },
    });
  });
});
