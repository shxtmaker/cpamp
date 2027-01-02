import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  isPersistedOpenAIKeyEntry,
  markPersistedOpenAIKeyEntry,
} from '@/utils/openAIKeyEntries';
import type { OpenAIFormApiKeyEntry } from '../types';
import {
  ProviderKeyCardList,
  buildKeyBindingToken,
  ensureOpenAIKeyRowId,
  findForbiddenKeyHeaders,
  mergePerKeyHeaders,
  type ProviderKeyCardTestStatus,
} from './index';

const readRelativeText = async (relativePath: string): Promise<string> => {
  const fsModule = (await import(/* @vite-ignore */ ['node', 'fs'].join(':'))) as {
    readFileSync: (file: URL, encoding: 'utf8') => string;
  };
  return fsModule.readFileSync(new URL(relativePath, import.meta.url), 'utf8');
};

vi.mock('react-i18next', () => ({
  useTranslation: () => ({
    t: (key: string, options?: { defaultValue?: string }) => options?.defaultValue ?? key,
  }),
}));

vi.mock('../OpenAIKeyTestStatusIndicator', () => ({
  OpenAIKeyTestStatusIndicator: ({ status }: { status: string }) => (
    <span data-testid="mock-status-dot" data-status={status} />
  ),
}));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const extractText = (node: ReactTestInstance): string =>
  node.children
    .map((child) => (typeof child === 'string' || typeof child === 'number' ? String(child) : extractText(child)))
    .join('');

describe('ProviderKeyCardList', () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  afterEach(() => {
    vi.restoreAllMocks();
  });

  it('uses container-type: inline-size with 520px breakpoint, rhythm tokens, and cardized ModelInputList rules', async () => {
    const [providerKeyCardListScss, formRhythmScss, modelInputListScss, aiProvidersPageScss] =
      await Promise.all([
        readRelativeText('./ProviderKeyCardList.module.scss'),
        readRelativeText('../styles/_provider-form-rhythm.scss'),
        readRelativeText('../../ui/ModelInputList.module.scss'),
        readRelativeText('../../../features/aiProviders/AiProvidersPage.module.scss'),
      ]);

    expect(providerKeyCardListScss).toContain('container-type: inline-size');
    expect(providerKeyCardListScss).toContain('max-width: 519px');
    expect(providerKeyCardListScss).toContain('grid-template-columns: 120px minmax(0, 1fr) auto');
    expect(providerKeyCardListScss).toContain('min-width: 0');
    expect(formRhythmScss).toContain('--provider-section-gap: 16px');
    expect(formRhythmScss).toContain('--provider-card-padding: 16px');
    expect(formRhythmScss).toContain('--provider-field-gap: 12px');
    expect(formRhythmScss).toContain('--provider-label-gap: 6px');
    expect(formRhythmScss).toContain('--provider-hint-gap: 4px');
    expect(formRhythmScss).toContain('--provider-inline-gap: 8px');
    expect(formRhythmScss).toContain(':global(.form-group)');
    expect(modelInputListScss).toContain('container-type: inline-size');
    expect(modelInputListScss).toContain('repeat(auto-fit, minmax(min(100%, 200px), 1fr))');
    expect(modelInputListScss).toContain('flex-wrap: wrap');
    expect(modelInputListScss).toContain('gap: 8px 14px');
    expect(aiProvidersPageScss).not.toContain('.keyTableShell');
  });

  it('binds reveal state and test status to stable rowId + keyDigest + proxyUrl and collapses on edit, delete, or scope change', () => {
    const entryA: OpenAIFormApiKeyEntry = { apiKey: 'sk-first-secret', proxyUrl: 'http://p1:8080' };
    const entryB: OpenAIFormApiKeyEntry = { apiKey: 'sk-second-secret', proxyUrl: 'http://p2:8080' };
    let entries: OpenAIFormApiKeyEntry[] = [entryA, entryB];
    const rowIdA = ensureOpenAIKeyRowId(entryA);
    const rowIdB = ensureOpenAIKeyRowId(entryB);
    expect(rowIdA).not.toBe(rowIdB);

    const statusMap = new Map<string, ProviderKeyCardTestStatus>([
      [buildKeyBindingToken(rowIdA, entryA), { status: 'success', message: '' }],
      [buildKeyBindingToken(rowIdB, entryB), { status: 'error', message: '401 invalid' }],
    ]);

    let scopeKey = 'provider-1';
    let renderer!: ReactTestRenderer;
    const renderList = () => (
      <ProviderKeyCardList
        entries={entries}
        onChange={(next) => {
          entries = next;
          renderer.update(renderList());
        }}
        scopeKey={scopeKey}
        keyStatusesByToken={statusMap}
        onTestKey={vi.fn()}
        showStatus
      />
    );

    act(() => {
      renderer = create(renderList());
    });

    // Initially masked as password inputs
    const keyInputs = () =>
      renderer.root
        .findAllByType('input')
        .filter((node) => node.props.placeholder === 'ai_providers.openai_key_placeholder');
    expect(keyInputs()[0].props.type).toBe('password');
    expect(keyInputs()[1].props.type).toBe('password');

    // Status indicators reflect rowId+digest+proxyUrl bound statuses
    const statusDots = () => renderer.root.findAllByProps({ 'data-testid': 'mock-status-dot' });
    expect(statusDots()[0].props['data-status']).toBe('success');
    expect(statusDots()[1].props['data-status']).toBe('error');

    // Reveal row 2 (index 1)
    const revealButtons = renderer.root
      .findAllByType('button')
      .filter((btn) => btn.props['aria-label'] === '显示明文');
    act(() => {
      revealButtons[1].props.onClick();
    });
    expect(keyInputs()[0].props.type).toBe('password');
    expect(keyInputs()[1].props.type).toBe('text');

    // Editing row 2's API key collapses plaintext and invalidates old status token
    act(() => {
      keyInputs()[1].props.onChange({ target: { value: 'sk-second-edited' } });
    });
    expect(keyInputs()[1].props.type).toBe('password');
    expect(statusDots()[1].props['data-status']).toBe('idle');

    // Re-reveal row 2 then delete row 1 -> row 2 must collapse (no inherited reveal state)
    const revealButtonsAgain = renderer.root
      .findAllByType('button')
      .filter((btn) => btn.props['aria-label'] === '显示明文');
    act(() => {
      revealButtonsAgain[1].props.onClick();
    });
    expect(keyInputs()[1].props.type).toBe('text');

    const deleteButtons = renderer.root
      .findAllByType('button')
      .filter((btn) => String(btn.props['aria-label'] ?? '').startsWith('common.delete #'));
    act(() => {
      deleteButtons[0].props.onClick();
    });
    expect(entries).toHaveLength(1);
    expect(ensureOpenAIKeyRowId(entries[0])).toBe(rowIdB);
    expect(keyInputs()[0].props.type).toBe('password');

    // Reveal remaining row and switch target scopeKey -> immediately collapses plaintext
    const singleRevealBtn = renderer.root
      .findAllByType('button')
      .find((btn) => btn.props['aria-label'] === '显示明文');
    act(() => {
      singleRevealBtn?.props.onClick();
    });
    expect(keyInputs()[0].props.type).toBe('text');

    scopeKey = 'provider-2';
    act(() => {
      renderer.update(renderList());
    });
    expect(keyInputs()[0].props.type).toBe('password');

    act(() => renderer.unmount());
  });

  it('preserves persisted keyless entry metadata and read-only headers when key_headers_v1 is disabled', () => {
    const persistedKeyless = markPersistedOpenAIKeyEntry<OpenAIFormApiKeyEntry>(
      {
        apiKey: '',
        proxyUrl: 'http://proxy.internal:8080',
        headers: { 'X-Tenant-Id': 'tenant-a' },
      },
      0,
      true
    );
    let entries: OpenAIFormApiKeyEntry[] = [persistedKeyless];
    let renderer!: ReactTestRenderer;

    const renderList = (supportsKeyHeaders: boolean) => (
      <ProviderKeyCardList
        entries={entries}
        onChange={(next) => {
          entries = next;
          renderer.update(renderList(supportsKeyHeaders));
        }}
        supportsKeyHeaders={supportsKeyHeaders}
      />
    );

    act(() => {
      renderer = create(renderList(false));
    });

    // key_headers_v1 disabled -> toggle button is hidden
    const headerTogglesWhenDisabled = renderer.root
      .findAllByType('button')
      .filter((btn) => String(btn.props['data-testid'] ?? '').startsWith('key-headers-toggle-'));
    expect(headerTogglesWhenDisabled).toHaveLength(0);

    // Editing proxyUrl still preserves persisted keyless state & hidden headers without data loss
    const proxyInput = renderer.root
      .findAllByType('input')
      .find((input) => input.props.placeholder === 'ai_providers.openai_proxy_placeholder');
    act(() => {
      proxyInput?.props.onChange({ target: { value: 'http://proxy.internal:9090' } });
    });

    expect(isPersistedOpenAIKeyEntry(entries[0])).toBe(true);
    expect(entries[0].headers).toEqual({ 'X-Tenant-Id': 'tenant-a' });
    expect(entries[0].proxyUrl).toBe('http://proxy.internal:9090');

    // Enable key_headers_v1 -> toggle button appears with count badge and reveals editor
    act(() => {
      renderer.update(renderList(true));
    });
    const headerToggle = renderer.root
      .findAllByType('button')
      .find((btn) => String(btn.props['data-testid'] ?? '').startsWith('key-headers-toggle-'));
    expect(headerToggle).toBeDefined();
    expect(extractText(headerToggle!)).toContain('1');

    act(() => {
      headerToggle!.props.onClick();
    });
    const panel = renderer.root.findAll(
      (node) => String(node.props?.['data-testid'] ?? '').startsWith('key-headers-panel-')
    );
    expect(panel.length).toBeGreaterThan(0);

    act(() => renderer.unmount());
  });

  it('detects forbidden controlled key headers and merges business headers case-insensitively', () => {
    expect(
      findForbiddenKeyHeaders({
        'X-Custom-Org': 'org-1',
        authorization: 'Bearer spoof',
        Host: 'evil.example',
        Cookie: 'sid=1',
      })
    ).toEqual(['authorization', 'Host', 'Cookie']);

    const merged = mergePerKeyHeaders(
      { 'X-Org': 'provider-org', 'X-Trace': '1' },
      { 'x-org': 'key-org', Authorization: 'Bearer blocked', 'X-Key-Tag': 'k1' }
    );
    expect(merged).toEqual({
      'x-org': 'key-org',
      'X-Trace': '1',
      'X-Key-Tag': 'k1',
    });
  });

  it('shows $CPA-SESSION-ID prefix warning hint inside per-key headers panel without any one-click target header fill button', () => {
    const entry: OpenAIFormApiKeyEntry = { apiKey: 'sk-open-1' };
    let renderer!: ReactTestRenderer;
    act(() => {
      renderer = create(
        <ProviderKeyCardList
          entries={[entry]}
          onChange={vi.fn()}
          supportsKeyHeaders
        />
      );
    });

    const toggleBtn = renderer.root
      .findAllByType('button')
      .find((btn) => String(btn.props['data-testid'] ?? '').startsWith('key-headers-toggle-'));
    expect(toggleBtn).toBeDefined();

    act(() => {
      toggleBtn!.props.onClick();
    });

    const panel = renderer.root.find(
      (node) => String(node.props?.['data-testid'] ?? '').startsWith('key-headers-panel-')
    );
    const panelText = extractText(panel);
    expect(panelText).toContain('$CPA-SESSION-ID');
    expect(panelText).toContain('OpenCode');
    expect(panelText).toContain('CommandCode');

    const panelButtons = panel.findAllByType('button');
    for (const btn of panelButtons) {
      const text = extractText(btn).toLowerCase();
      expect(text).not.toContain('x-opencode-session');
      expect(text).not.toContain('commandcode-session-id');
      expect(text).not.toContain('$cpa-session-id');
    }

    act(() => renderer.unmount());
  });
});
