import { useEffect, useMemo, useRef, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { HeaderInputList } from '@/components/ui/HeaderInputList';
import {
  IconCheck,
  IconChevronDown,
  IconChevronUp,
  IconCopy,
  IconEye,
  IconEyeOff,
  IconPlus,
} from '@/components/ui/icons';
import { copyToClipboard } from '@/utils/clipboard';
import {
  MAX_CREDENTIAL_WEIGHT,
  getCredentialWeightError,
  toCredentialWeightInputValue,
} from '@/utils/credentialWeight';
import { buildHeaderObject, headersToEntries, type HeaderEntry } from '@/utils/headers';
import { getOpenAIKeyCount, updateOpenAIApiKey } from '@/utils/openAIKeyEntries';
import { OpenAIKeyTestStatusIndicator } from '../OpenAIKeyTestStatusIndicator';
import type { OpenAIFormApiKeyEntry } from '../types';
import { buildApiKeyEntry } from '../utils';
import {
  buildKeyBindingToken,
  ensureOpenAIKeyRowId,
  findForbiddenKeyHeaders,
  preserveOpenAIKeyDraftIdentity,
} from './keyRowIdentity';
import styles from './ProviderKeyCardList.module.scss';

export interface ProviderKeyCardTestStatus {
  status: 'idle' | 'loading' | 'success' | 'error';
  message?: string;
}

export interface ProviderKeyCardChangeMeta {
  action: 'edit' | 'add' | 'remove';
  index?: number;
  rowId?: string;
  field?: 'apiKey' | 'weight' | 'proxyUrl' | 'headers';
}

export interface ProviderKeyCardListProps {
  entries: OpenAIFormApiKeyEntry[];
  onChange: (nextEntries: OpenAIFormApiKeyEntry[], meta: ProviderKeyCardChangeMeta) => void;
  /** Changing scopeKey (e.g. target provider or connection) immediately collapses revealed secrets. */
  scopeKey?: string;
  disabled?: boolean;
  testing?: boolean;
  /** Test statuses bound to `rowId + keyDigest + proxyUrl` tokens. */
  keyStatusesByToken?: ReadonlyMap<string, ProviderKeyCardTestStatus>;
  /** Optional legacy index-based fallback statuses when token map does not contain the entry. */
  keyStatusesByIndex?: ReadonlyArray<ProviderKeyCardTestStatus | undefined>;
  onTestKey?: (index: number, meta: { rowId: string; bindingToken: string }) => void | Promise<unknown>;
  canTestKey?: (index: number, entry: OpenAIFormApiKeyEntry) => boolean;
  /** When true (CPA capabilities includes `key_headers_v1`), displays per-key headers collapsible editor. */
  supportsKeyHeaders?: boolean;
  /** Whether to render the top count + add toolbar. Defaults to true. */
  showToolbar?: boolean;
  /** Whether to show connectivity indicator + accessible status label on each card. */
  showStatus?: boolean;
}

const getStatusLabel = (
  status: ProviderKeyCardTestStatus['status'],
  t: (key: string, options?: Record<string, unknown>) => string
): string => {
  switch (status) {
    case 'success':
      return t('ai_providers.key_status_success', { defaultValue: '可用' });
    case 'error':
      return t('ai_providers.key_status_error', { defaultValue: '异常' });
    case 'loading':
      return t('ai_providers.key_status_loading', { defaultValue: '测试中' });
    default:
      return t('ai_providers.key_status_idle', { defaultValue: '未测试' });
  }
};

export function ProviderKeyCardList({
  entries,
  onChange,
  scopeKey = 'default',
  disabled = false,
  testing = false,
  keyStatusesByToken,
  keyStatusesByIndex,
  onTestKey,
  canTestKey,
  supportsKeyHeaders = false,
  showToolbar = true,
  showStatus = Boolean(onTestKey),
}: ProviderKeyCardListProps) {
  const { t } = useTranslation();
  const list = useMemo(
    () => (entries.length ? entries : [buildApiKeyEntry()]),
    [entries]
  );

  // Assign stable client-side rowIds that do not depend on array index.
  const rowMetaList = useMemo(
    () =>
      list.map((entry) => {
        const rowId = ensureOpenAIKeyRowId(entry);
        const bindingToken = buildKeyBindingToken(rowId, entry);
        return { entry, rowId, bindingToken };
      }),
    [list]
  );

  const rowOrderSignature = useMemo(
    () => rowMetaList.map((item) => item.rowId).join('|'),
    [rowMetaList]
  );

  // Reveal state is strictly bound to scopeKey + rowId + keyDigest + proxyUrl + order signature.
  const [revealState, setRevealState] = useState<{
    scopeKey: string;
    orderSignature: string;
    tokensByRowId: Record<string, string>;
  }>({
    scopeKey,
    orderSignature: rowOrderSignature,
    tokensByRowId: {},
  });

  const [expandedHeadersState, setExpandedHeadersState] = useState<{
    scopeKey: string;
    rowIds: Record<string, boolean>;
  }>({
    scopeKey,
    rowIds: {},
  });

  const [headerDraftsByRowId, setHeaderDraftsByRowId] = useState<Record<string, HeaderEntry[]>>({});
  const [copiedRowId, setCopiedRowId] = useState<string | null>(null);
  const copyTimerRef = useRef<number | undefined>(undefined);

  useEffect(() => {
    return () => {
      if (copyTimerRef.current !== undefined) {
        window.clearTimeout(copyTimerRef.current);
      }
    };
  }, []);

  const controlsDisabled = disabled || testing;

  const isRowRevealed = (rowId: string, bindingToken: string): boolean => {
    if (revealState.scopeKey !== scopeKey || revealState.orderSignature !== rowOrderSignature) {
      return false;
    }
    return revealState.tokensByRowId[rowId] === bindingToken;
  };

  const toggleReveal = (rowId: string, bindingToken: string) => {
    setRevealState((prev) => {
      const sameContext =
        prev.scopeKey === scopeKey && prev.orderSignature === rowOrderSignature;
      const nextTokens = sameContext ? { ...prev.tokensByRowId } : {};
      if (nextTokens[rowId] === bindingToken) {
        delete nextTokens[rowId];
      } else {
        nextTokens[rowId] = bindingToken;
      }
      return {
        scopeKey,
        orderSignature: rowOrderSignature,
        tokensByRowId: nextTokens,
      };
    });
  };

  const isHeadersExpanded = (rowId: string): boolean =>
    expandedHeadersState.scopeKey === scopeKey && Boolean(expandedHeadersState.rowIds[rowId]);

  const toggleHeadersExpanded = (rowId: string, entry: OpenAIFormApiKeyEntry) => {
    setExpandedHeadersState((prev) => {
      const base = prev.scopeKey === scopeKey ? prev.rowIds : {};
      const nextOpen = !base[rowId];
      if (nextOpen) {
        setHeaderDraftsByRowId((drafts) => ({
          ...drafts,
          [rowId]: headersToEntries(entry.headers),
        }));
      }
      return {
        scopeKey,
        rowIds: { ...base, [rowId]: nextOpen },
      };
    });
  };

  const handleCopyProxy = async (rowId: string, proxyUrl: string) => {
    const trimmed = proxyUrl.trim();
    if (!trimmed) return;
    const copied = await copyToClipboard(trimmed);
    if (!copied) return;
    setCopiedRowId(rowId);
    if (copyTimerRef.current !== undefined) {
      window.clearTimeout(copyTimerRef.current);
    }
    if (typeof window !== 'undefined') {
      copyTimerRef.current = window.setTimeout(() => {
        setCopiedRowId((current) => (current === rowId ? null : current));
      }, 1500);
    }
  };

  const updateApiKey = (index: number, rowId: string, value: string) => {
    const next = list.map((entry, idx) =>
      idx === index
        ? preserveOpenAIKeyDraftIdentity(entry, updateOpenAIApiKey(entry, value))
        : entry
    );
    // Explicitly collapse revealed state for edited row.
    setRevealState((prev) => {
      if (prev.scopeKey !== scopeKey || !prev.tokensByRowId[rowId]) return prev;
      const nextTokens = { ...prev.tokensByRowId };
      delete nextTokens[rowId];
      return { ...prev, tokensByRowId: nextTokens };
    });
    onChange(next, { action: 'edit', index, rowId, field: 'apiKey' });
  };

  const updateWeight = (index: number, rowId: string, raw: string) => {
    const weight = toCredentialWeightInputValue(raw);
    const next = list.map((entry, idx) =>
      idx === index
        ? preserveOpenAIKeyDraftIdentity(entry, {
            ...entry,
            weight,
          })
        : entry
    );
    onChange(next, { action: 'edit', index, rowId, field: 'weight' });
  };

  const updateProxyUrl = (index: number, rowId: string, value: string) => {
    const next = list.map((entry, idx) =>
      idx === index
        ? preserveOpenAIKeyDraftIdentity(entry, {
            ...entry,
            proxyUrl: value,
          })
        : entry
    );
    // Editing proxyUrl invalidates reveal binding for this row.
    setRevealState((prev) => {
      if (prev.scopeKey !== scopeKey || !prev.tokensByRowId[rowId]) return prev;
      const nextTokens = { ...prev.tokensByRowId };
      delete nextTokens[rowId];
      return { ...prev, tokensByRowId: nextTokens };
    });
    onChange(next, { action: 'edit', index, rowId, field: 'proxyUrl' });
  };

  const updateKeyHeaders = (index: number, rowId: string, nextHeaderEntries: HeaderEntry[]) => {
    setHeaderDraftsByRowId((prev) => ({ ...prev, [rowId]: nextHeaderEntries }));
    const nextHeadersObject = buildHeaderObject(nextHeaderEntries);
    const next = list.map((entry, idx) =>
      idx === index
        ? preserveOpenAIKeyDraftIdentity(entry, {
            ...entry,
            headers: Object.keys(nextHeadersObject).length > 0 ? nextHeadersObject : undefined,
          })
        : entry
    );
    onChange(next, { action: 'edit', index, rowId, field: 'headers' });
  };

  const addEntry = () => {
    const created = buildApiKeyEntry();
    const rowId = ensureOpenAIKeyRowId(created);
    onChange([...list, created], { action: 'add', index: list.length, rowId });
  };

  const removeEntry = (index: number, rowId: string) => {
    const remaining = list.filter((_, idx) => idx !== index);
    const next = remaining.length ? remaining : [buildApiKeyEntry()];
    // Collapse revealed keys on removal so no sibling row can inherit reveal state.
    setRevealState({
      scopeKey,
      orderSignature: next.map((item) => ensureOpenAIKeyRowId(item)).join('|'),
      tokensByRowId: {},
    });
    onChange(next, { action: 'remove', index, rowId });
  };

  return (
    <div className={styles.root} data-testid="provider-key-card-list">
      {showToolbar && (
        <div className={styles.toolbar}>
          <span className={styles.countLabel}>
            {t('ai_providers.openai_keys_count')}: {getOpenAIKeyCount(list)}
          </span>
          <Button
            type="button"
            variant="secondary"
            size="sm"
            onClick={addEntry}
            disabled={controlsDisabled}
          >
            <IconPlus size={13} />
            {t('ai_providers.openai_keys_add_btn')}
          </Button>
        </div>
      )}

      <div className={styles.listContainer} role="list">
        {rowMetaList.map(({ entry, rowId, bindingToken }, index) => {
          const revealed = isRowRevealed(rowId, bindingToken);
          const tokenStatus = keyStatusesByToken?.get(bindingToken);
          const fallbackStatus = !keyStatusesByToken ? keyStatusesByIndex?.[index] : undefined;
          const resolvedStatus = tokenStatus ?? fallbackStatus ?? { status: 'idle', message: '' };
          const weightError = getCredentialWeightError(entry.weight);
          const testable = canTestKey ? canTestKey(index, entry) : true;
          const keyHeadersRecord = entry.headers ?? {};
          const keyHeaderCount = Object.keys(keyHeadersRecord).length;
          const headersOpen = supportsKeyHeaders && isHeadersExpanded(rowId);
          const headerEntries = headerDraftsByRowId[rowId] ?? headersToEntries(entry.headers);
          const forbiddenHeaders = supportsKeyHeaders
            ? findForbiddenKeyHeaders(entry.headers)
            : [];
          const statusText = getStatusLabel(resolvedStatus.status, t);
          const statusTextClassName = [
            styles.statusText,
            resolvedStatus.status === 'success'
              ? styles.statusTextSuccess
              : resolvedStatus.status === 'error'
                ? styles.statusTextError
                : resolvedStatus.status === 'loading'
                  ? styles.statusTextLoading
                  : '',
          ]
            .filter(Boolean)
            .join(' ');

          return (
            <div
              key={rowId}
              role="listitem"
              className={styles.card}
              data-testid={`provider-key-card-${rowId}`}
              data-row-id={rowId}
            >
              {/* 首行：[#序号] + [连通状态指示灯+无障碍文字] + [API Key 输入框(内置显隐)] + [单测] + [删除] */}
              <div className={styles.primaryRow}>
                <div className={styles.metaCluster}>
                  <span className={styles.indexBadge}>#{index + 1}</span>
                  {showStatus && (
                    <span className={styles.statusCell} data-testid="provider-key-status">
                      <OpenAIKeyTestStatusIndicator
                        status={resolvedStatus.status}
                        message={resolvedStatus.message || ''}
                      />
                      <span className={statusTextClassName}>{statusText}</span>
                    </span>
                  )}
                </div>

                <div className={styles.keyInputWrap}>
                  <input
                    type={revealed ? 'text' : 'password'}
                    autoComplete="off"
                    value={entry.apiKey}
                    onChange={(e) => updateApiKey(index, rowId, e.target.value)}
                    disabled={controlsDisabled}
                    className={`input ${styles.keyInput}`}
                    placeholder={t('ai_providers.openai_key_placeholder')}
                    aria-label={`${t('common.api_key', { defaultValue: 'API Key' })} #${index + 1}`}
                  />
                  <button
                    type="button"
                    className={styles.inputActionBtn}
                    onClick={() => toggleReveal(rowId, bindingToken)}
                    disabled={controlsDisabled || !entry.apiKey}
                    aria-label={
                      revealed
                        ? t('common.hide', { defaultValue: '隐藏' })
                        : t('common.reveal', { defaultValue: '显示明文' })
                    }
                    title={
                      revealed
                        ? t('common.hide', { defaultValue: '隐藏' })
                        : t('common.reveal', { defaultValue: '显示明文' })
                    }
                  >
                    {revealed ? <IconEyeOff size={14} /> : <IconEye size={14} />}
                  </button>
                </div>

                <div className={styles.primaryActions}>
                  {onTestKey && (
                    <Button
                      type="button"
                      variant="secondary"
                      size="xs"
                      onClick={() => void onTestKey(index, { rowId, bindingToken })}
                      disabled={controlsDisabled || !testable}
                      loading={resolvedStatus.status === 'loading'}
                    >
                      {t('ai_providers.openai_test_single_action')}
                    </Button>
                  )}
                  <Button
                    type="button"
                    variant="ghost"
                    size="xs"
                    onClick={() => removeEntry(index, rowId)}
                    disabled={controlsDisabled || list.length <= 1}
                    aria-label={`${t('common.delete')} #${index + 1}`}
                  >
                    {t('common.delete')}
                  </Button>
                </div>
              </div>

              {/* 次行：[权重 120px] + [代理 URL minmax(0,1fr) 完整展示可复制] + [Key 级请求头折叠入口（仅 key_headers_v1）] */}
              <div
                className={`${styles.secondaryRow} ${
                  !supportsKeyHeaders ? styles.secondaryRowNoHeaders : ''
                }`}
              >
                <div className={styles.fieldBlock}>
                  <label className={styles.fieldLabel} htmlFor={`key-weight-${rowId}`}>
                    {t('ai_providers.weight_label')}
                  </label>
                  <input
                    id={`key-weight-${rowId}`}
                    type="text"
                    inputMode="text"
                    value={entry.weight ?? ''}
                    onChange={(e) => updateWeight(index, rowId, e.target.value)}
                    disabled={controlsDisabled}
                    className={`input ${styles.fieldInput}`}
                    placeholder="1"
                    aria-invalid={Boolean(weightError)}
                    aria-label={`${t('ai_providers.weight_label')} ${index + 1}`}
                  />
                  {weightError && (
                    <span className={styles.fieldError} role="alert">
                      {t(
                        weightError === 'maximum'
                          ? 'ai_providers.weight_error_maximum'
                          : 'ai_providers.weight_error_integer',
                        { max: MAX_CREDENTIAL_WEIGHT.toLocaleString() }
                      )}
                    </span>
                  )}
                </div>

                <div className={styles.fieldBlock}>
                  <label className={styles.fieldLabel} htmlFor={`key-proxy-${rowId}`}>
                    {t('ai_providers.proxy_url_label', { defaultValue: '代理地址' })}
                  </label>
                  <div className={styles.proxyInputWrap}>
                    <input
                      id={`key-proxy-${rowId}`}
                      type="text"
                      value={entry.proxyUrl ?? ''}
                      onChange={(e) => updateProxyUrl(index, rowId, e.target.value)}
                      disabled={controlsDisabled}
                      className={`input ${styles.proxyInput}`}
                      placeholder={t('ai_providers.openai_proxy_placeholder')}
                      aria-label={`${t('ai_providers.proxy_url_label', { defaultValue: '代理地址' })} #${index + 1}`}
                    />
                    {entry.proxyUrl?.trim() ? (
                      <button
                        type="button"
                        className={styles.inputActionBtn}
                        onClick={() => void handleCopyProxy(rowId, entry.proxyUrl ?? '')}
                        aria-label={t('common.copy', { defaultValue: '复制' })}
                        title={
                          copiedRowId === rowId
                            ? t('common.copied', { defaultValue: '已复制' })
                            : t('common.copy', { defaultValue: '复制' })
                        }
                      >
                        {copiedRowId === rowId ? <IconCheck size={13} /> : <IconCopy size={13} />}
                      </button>
                    ) : null}
                  </div>
                </div>

                {supportsKeyHeaders && (
                  <div className={styles.headersTriggerCell}>
                    <Button
                      type="button"
                      variant="secondary"
                      size="sm"
                      className={styles.headersTriggerBtn}
                      onClick={() => toggleHeadersExpanded(rowId, entry)}
                      disabled={controlsDisabled}
                      aria-expanded={headersOpen}
                      data-testid={`key-headers-toggle-${rowId}`}
                    >
                      <span>
                        {t('ai_providers.key_headers_toggle_label', { defaultValue: 'Key 请求头' })}
                      </span>
                      {keyHeaderCount > 0 && (
                        <span className={styles.headersCountPill}>{keyHeaderCount}</span>
                      )}
                      {headersOpen ? <IconChevronUp size={14} /> : <IconChevronDown size={14} />}
                    </Button>
                  </div>
                )}
              </div>

              {/* 可折叠 Key 级自定义请求头面板（仅 capabilities 包含 key_headers_v1 时可见） */}
              {headersOpen && (
                <div className={styles.headersPanel} data-testid={`key-headers-panel-${rowId}`}>
                  <p className={styles.headersHint}>
                    {t('ai_providers.key_headers_hint', {
                      defaultValue:
                        '大小写无关覆盖提供商级同名业务头；禁止覆盖 Authorization、Host、Cookie、Content-Length、Transfer-Encoding 等受控头。',
                    })}
                  </p>
                  <p className={styles.headersHint}>
                    {t('ai_providers.custom_headers_variable_hint', {
                      defaultValue:
                        '请求头值支持 $Header-Name（读取入站头）与 $CPA-SESSION-ID。注意：$CPA-SESSION-ID 会输出 CPA 内部原始亲和 ID（含 header: / claude: 等协议前缀），请勿用于 OpenCode / CommandCode 会话头；目标头留空即可走自动适配。',
                    })}
                  </p>
                  {forbiddenHeaders.length > 0 && (
                    <div className={styles.headersWarning} role="alert">
                      {t('ai_providers.key_headers_forbidden_warning', {
                        headers: forbiddenHeaders.join(', '),
                        defaultValue: '以下受控请求头将被网关拒绝或忽略：{{headers}}',
                      })}
                    </div>
                  )}
                  <HeaderInputList
                    entries={headerEntries}
                    onChange={(nextHeaderEntries) =>
                      updateKeyHeaders(index, rowId, nextHeaderEntries)
                    }
                    addLabel={t('common.custom_headers_add')}
                    keyPlaceholder={t('common.custom_headers_key_placeholder')}
                    valuePlaceholder={t('common.custom_headers_value_placeholder')}
                    removeButtonTitle={t('common.delete')}
                    removeButtonAriaLabel={t('common.delete')}
                    disabled={controlsDisabled}
                    allowEmpty
                  />
                </div>
              )}
            </div>
          );
        })}
      </div>
    </div>
  );
}
