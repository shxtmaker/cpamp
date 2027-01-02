import { act, create, type ReactTestInstance, type ReactTestRenderer } from 'react-test-renderer';
import { afterEach, describe, expect, it } from 'vitest';
import { I18nextProvider } from 'react-i18next';
import i18n from '@/i18n';
import enLocale from '@/i18n/locales/en.json';
import ruLocale from '@/i18n/locales/ru.json';
import zhCNLocale from '@/i18n/locales/zh-CN.json';
import zhTWLocale from '@/i18n/locales/zh-TW.json';
import { buildHeaderObject, headersToEntries } from '@/utils/headers';
import { SubscriptionSessionHeaderNotice } from './SubscriptionSessionHeaderNotice';

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const renderers: ReactTestRenderer[] = [];

const extractText = (node: ReactTestInstance | string | number): string => {
  if (typeof node === 'string' || typeof node === 'number') return String(node);
  return node.children.map((child) => extractText(child)).join(' ');
};

const renderNotice = (
  props: React.ComponentProps<typeof SubscriptionSessionHeaderNotice>
): ReactTestRenderer => {
  let renderer!: ReactTestRenderer;
  act(() => {
    renderer = create(
      <I18nextProvider i18n={i18n}>
        <SubscriptionSessionHeaderNotice {...props} />
      </I18nextProvider>
    );
  });
  renderers.push(renderer);
  return renderer;
};

afterEach(() => {
  for (const renderer of renderers.splice(0)) {
    act(() => renderer.unmount());
  }
});

describe('SubscriptionSessionHeaderNotice (F08)', () => {
  it('stays hidden when subscription_session_headers_v1 capability is inactive or baseUrl does not match', () => {
    const disabledRenderer = renderNotice({
      enabled: false,
      baseUrl: 'https://opencode.ai/inference/go/openai/v1',
      providerHeaders: [],
    });
    expect(
      disabledRenderer.root.findAllByProps({ 'data-testid': 'subscription-session-header-notice' })
    ).toHaveLength(0);

    const nonMatchRenderer = renderNotice({
      enabled: true,
      baseUrl: 'https://opencode.ai/zenith/v1',
      providerHeaders: [],
    });
    expect(
      nonMatchRenderer.root.findAllByProps({ 'data-testid': 'subscription-session-header-notice' })
    ).toHaveLength(0);
  });

  it('renders all 4 effective states without any one-click fill button', () => {
    // 1. Auto-adapted
    const autoRenderer = renderNotice({
      enabled: true,
      baseUrl: 'https://opencode.ai/inference/go/openai/v1',
      providerHeaders: [],
      apiKeyEntries: [{}],
      includeKeyHeaders: true,
    });
    const autoStateNode = autoRenderer.root.findByProps({
      'data-subscription-header-state': 'auto',
    });
    expect(autoStateNode.props['data-subscription-header-name']).toBe('x-opencode-session');
    expect(extractText(autoRenderer.root)).toContain('x-opencode-session');
    expect(autoRenderer.root.findAllByType('button')).toHaveLength(0);

    // 2. Static override (case-insensitive save & reload consistency)
    const draftHeaders = [{ key: 'X-OpenCode-Session', value: 'ses_fixed_team_001' }];
    const saved = buildHeaderObject(draftHeaders);
    const reloadedEntries = headersToEntries({
      'X-Opencode-Session': saved['X-OpenCode-Session'],
    });
    const staticRenderer = renderNotice({
      enabled: true,
      baseUrl: 'https://opencode.ai/zen/go/v1',
      providerHeaders: reloadedEntries,
    });
    const staticStateNode = staticRenderer.root.findByProps({
      'data-subscription-header-state': 'static',
    });
    expect(staticStateNode.props['data-subscription-header-name']).toBe('x-opencode-session');
    expect(staticRenderer.root.findAllByType('button')).toHaveLength(0);

    // 3. Dynamic variable override (partial Key #2 annotated)
    const dynamicRenderer = renderNotice({
      enabled: true,
      baseUrl: 'https://api.commandcode.ai/provider/v1',
      providerHeaders: [],
      apiKeyEntries: [
        { headers: {} },
        { headers: { 'commandcode-session-id': '$CPA-SESSION-ID' } },
      ],
      includeKeyHeaders: true,
    });
    const dynamicStateNode = dynamicRenderer.root.findByProps({
      'data-subscription-header-state': 'dynamic',
    });
    expect(dynamicStateNode.props['data-subscription-header-name']).toBe('CommandCode-Session-Id');
    const dynamicText = extractText(dynamicRenderer.root);
    expect(dynamicText).toContain('#2');
    expect(dynamicText).toContain('$CPA-SESSION-ID');
    expect(dynamicText).toContain('CommandCode-Session-Id');
    expect(dynamicRenderer.root.findAllByType('button')).toHaveLength(0);

    // 4. Invalid explicit configuration (provider + Key #1 override)
    const invalidRenderer = renderNotice({
      enabled: true,
      baseUrl: 'https://api.commandcode.ai/provider/v1',
      providerHeaders: [],
      apiKeyEntries: [{ headers: { 'COMMANDCODE-SESSION-ID': 'undefined' } }, {}],
      includeKeyHeaders: true,
    });
    const invalidStateNode = invalidRenderer.root.findByProps({
      'data-subscription-header-state': 'invalid',
    });
    expect(invalidStateNode.props['data-subscription-header-name']).toBe('CommandCode-Session-Id');
    const invalidText = extractText(invalidRenderer.root);
    expect(invalidText).toContain('#1');
    expect(invalidText).toContain('400');
    expect(invalidRenderer.root.findAllByType('button')).toHaveLength(0);
  });

  it('defines all subscription session header and variable hint keys across all 4 locales', () => {
    const requiredKeys = [
      'custom_headers_variable_hint',
      'subscription_session_header_auto_title',
      'subscription_session_header_auto_desc',
      'subscription_session_header_static_title',
      'subscription_session_header_static_desc',
      'subscription_session_header_static_keys_desc',
      'subscription_session_header_dynamic_title',
      'subscription_session_header_dynamic_desc',
      'subscription_session_header_dynamic_keys_desc',
      'subscription_session_header_invalid_title',
      'subscription_session_header_invalid_desc',
      'subscription_session_header_invalid_keys_desc',
    ] as const;

    const locales: Record<string, { ai_providers: Record<string, string> }> = {
      en: enLocale as { ai_providers: Record<string, string> },
      'zh-CN': zhCNLocale as { ai_providers: Record<string, string> },
      'zh-TW': zhTWLocale as { ai_providers: Record<string, string> },
      ru: ruLocale as { ai_providers: Record<string, string> },
    };

    for (const [localeName, bundle] of Object.entries(locales)) {
      for (const key of requiredKeys) {
        const value = bundle.ai_providers[key];
        expect(typeof value, `${localeName}.ai_providers.${key}`).toBe('string');
        expect(value.trim().length, `${localeName}.ai_providers.${key}`).toBeGreaterThan(0);
      }
      expect(bundle.ai_providers.custom_headers_variable_hint).toContain('$CPA-SESSION-ID');
      expect(bundle.ai_providers.custom_headers_variable_hint).toContain('OpenCode');
      expect(bundle.ai_providers.custom_headers_variable_hint).toContain('CommandCode');
    }
  });
});
