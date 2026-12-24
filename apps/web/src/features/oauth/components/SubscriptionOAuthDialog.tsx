import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Button } from '@/components/ui/Button';
import { Input } from '@/components/ui/Input';
import { LoadingSpinner } from '@/components/ui/LoadingSpinner';
import { Modal } from '@/components/ui/Modal';
import { IconCheck, IconCopy, IconExternalLink, IconInfo, IconRefreshCw } from '@/components/ui/icons';
import { extensionsApi } from '@/services/api/extensions';
import type {
  OAuthChannelCapability,
  OAuthExtensionFlow,
  OAuthExtensionImportMode,
  OAuthExtensionImportResponse,
  OAuthExtensionSession,
} from '@/types';
import { OAUTH_CAPABILITY_DIMENSIONS } from '@/types';
import { copyToClipboard } from '@/utils/clipboard';
import {
  CAPABILITY_DIMENSION_LABELS,
  normalizeCapabilityStatus,
  type SubscriptionChannelMeta,
} from '../subscriptionChannels';
import styles from './SubscriptionOAuthDialog.module.scss';

export interface SubscriptionOAuthDialogProps {
  open: boolean;
  meta: SubscriptionChannelMeta | null;
  capability: OAuthChannelCapability | null;
  managerServiceBase: string;
  managementKey?: string;
  supported: boolean;
  writable: boolean;
  readOnlyReason?: string;
  onCredentialAdded: () => void;
  onNavigateAccounts: (provider: string) => void;
  onClose: () => void;
}

type ActiveTab = 'online' | 'import';

const IMPORT_MODE_LABELS: Record<OAuthExtensionImportMode, string> = {
  pat: '静态 PAT Token',
  api_key: '订阅 API Key',
  cli_json: '本地 CLI JSON',
  token_json: '凭据 JSON',
  client_credentials: '企业 OAuth2 Client Credentials',
};

const FLOW_LABELS: Record<OAuthExtensionFlow, string> = {
  browser: 'Browser PKCE + 远程回调 URL 粘贴',
  device: 'Device Code (RFC 8628) 终端码轮询',
  client_credentials: '企业 OAuth 2.0 Client Credentials',
};

export function SubscriptionOAuthDialog({
  open,
  meta,
  capability,
  managerServiceBase,
  managementKey,
  supported,
  writable,
  readOnlyReason,
  onCredentialAdded,
  onNavigateAccounts,
  onClose,
}: SubscriptionOAuthDialogProps) {
  const loginVerified = capability ? normalizeCapabilityStatus(capability.login) === 'verified' : false;
  const importVerified = capability ? normalizeCapabilityStatus(capability.import) === 'verified' : false;
  const canStartOnline = supported && writable && loginVerified && Boolean(managerServiceBase);
  const canImportOffline = supported && writable && importVerified && Boolean(managerServiceBase);

  const availableFlows = useMemo<OAuthExtensionFlow[]>(() => {
    const raw = capability?.flows?.length ? capability.flows : meta?.defaultFlows ?? [];
    return raw.filter(
      (f): f is OAuthExtensionFlow => f === 'browser' || f === 'device'
    );
  }, [capability?.flows, meta?.defaultFlows]);

  const availableImportModes = useMemo<OAuthExtensionImportMode[]>(() => {
    const raw = capability?.import_modes?.length
      ? capability.import_modes
      : meta?.defaultImportModes ?? [];
    return raw.filter(
      (m): m is OAuthExtensionImportMode =>
        m === 'pat' ||
        m === 'api_key' ||
        m === 'cli_json' ||
        m === 'token_json' ||
        m === 'client_credentials'
    );
  }, [capability?.import_modes, meta?.defaultImportModes]);

  const [activeTab, setActiveTab] = useState<ActiveTab>('online');
  const [selectedFlow, setSelectedFlow] = useState<OAuthExtensionFlow>('browser');
  const [selectedImportMode, setSelectedImportMode] = useState<OAuthExtensionImportMode>('pat');

  // Transient secret inputs kept strictly in component React memory (NEVER localStorage/sessionStorage).
  const [callbackUrl, setCallbackUrl] = useState('');
  const [tokenInput, setTokenInput] = useState('');
  const [rawJsonInput, setRawJsonInput] = useState('');
  const [clientIdInput, setClientIdInput] = useState('');
  const [clientSecretInput, setClientSecretInput] = useState('');
  const [customHostInput, setCustomHostInput] = useState('');
  const [allowedHostsInput, setAllowedHostsInput] = useState('');
  const [labelInput, setLabelInput] = useState('');
  const [proxyUrlInput, setProxyUrlInput] = useState('');

  const [session, setSession] = useState<OAuthExtensionSession | null>(null);
  const [importResult, setImportResult] = useState<OAuthExtensionImportResponse | null>(null);
  const [busy, setBusy] = useState(false);
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [copiedKey, setCopiedKey] = useState<string | null>(null);

  const pollTimerRef = useRef<number | null>(null);
  const abortRef = useRef<AbortController | null>(null);

  const clearTransientSecrets = useCallback(() => {
    setCallbackUrl('');
    setTokenInput('');
    setRawJsonInput('');
    setClientIdInput('');
    setClientSecretInput('');
  }, []);

  const stopPolling = useCallback(() => {
    if (pollTimerRef.current !== null) {
      window.clearTimeout(pollTimerRef.current);
      pollTimerRef.current = null;
    }
    if (abortRef.current) {
      abortRef.current.abort();
      abortRef.current = null;
    }
  }, []);

  // Reset all state and wipe secret inputs whenever dialog closes or switches channel.
  useEffect(() => {
    if (!open || !meta) {
      stopPolling();
      clearTransientSecrets();
      setSession(null);
      setImportResult(null);
      setErrorMessage(null);
      setCustomHostInput('');
      setAllowedHostsInput('');
      setLabelInput('');
      setProxyUrlInput('');
      return;
    }
    setActiveTab(loginVerified ? 'online' : 'import');
    setSelectedFlow(availableFlows[0] ?? 'browser');
    setSelectedImportMode(availableImportModes[0] ?? 'pat');
    setSession(null);
    setImportResult(null);
    setErrorMessage(null);
    clearTransientSecrets();
  }, [
    open,
    meta,
    loginVerified,
    availableFlows,
    availableImportModes,
    clearTransientSecrets,
    stopPolling,
  ]);

  // Ensure secrets and timers are wiped on unmount.
  useEffect(() => {
    return () => {
      stopPolling();
    };
  }, [stopPolling]);

  // Adaptive RFC 8628 device code polling loop using server-reported poll_interval_sec.
  useEffect(() => {
    if (
      !open ||
      !session ||
      session.flow !== 'device' ||
      session.status !== 'polling' ||
      !managerServiceBase
    ) {
      return;
    }
    let cancelled = false;
    const delayMs = Math.max(5, session.poll_interval_sec ?? 5) * 1000;
    const controller = new AbortController();
    abortRef.current = controller;

    pollTimerRef.current = window.setTimeout(async () => {
      try {
        const next = await extensionsApi.getOAuthExtensionSession(
          managerServiceBase,
          managementKey,
          session.session_id,
          controller.signal
        );
        if (cancelled) return;
        setSession(next);
        if (next.status === 'completed') {
          clearTransientSecrets();
          onCredentialAdded();
        } else if (next.status === 'failed' || next.status === 'expired') {
          setErrorMessage(next.error_message || '设备码授权未完成或已过期');
        }
      } catch (err) {
        if (cancelled) return;
        setErrorMessage(err instanceof Error ? err.message : '轮询设备授权状态失败');
      }
    }, delayMs);

    return () => {
      cancelled = true;
      stopPolling();
    };
  }, [
    open,
    session,
    managerServiceBase,
    managementKey,
    clearTransientSecrets,
    onCredentialAdded,
    stopPolling,
  ]);

  const parseAllowedHosts = (): string[] | undefined => {
    const hosts = allowedHostsInput
      .split(/[\s,]+/)
      .map((item) => item.trim())
      .filter(Boolean);
    return hosts.length > 0 ? hosts : undefined;
  };

  const handleStartSession = async () => {
    if (!meta || !canStartOnline) return;
    setBusy(true);
    setErrorMessage(null);
    setImportResult(null);
    try {
      const created = await extensionsApi.createOAuthExtensionSession(
        managerServiceBase,
        managementKey,
        {
          provider: meta.id,
          flow: selectedFlow,
          ...(proxyUrlInput.trim() ? { proxy_url: proxyUrlInput.trim() } : {}),
          ...(labelInput.trim() ? { label: labelInput.trim() } : {}),
          ...(capability?.requires_enterprise_host && customHostInput.trim()
            ? {
                custom_host: customHostInput.trim(),
                allowed_hosts: parseAllowedHosts(),
              }
            : {}),
        }
      );
      setSession(created);
      if (created.status === 'completed') {
        clearTransientSecrets();
        onCredentialAdded();
      }
    } catch (err) {
      setErrorMessage(err instanceof Error ? err.message : '创建受控 OAuth 会话失败');
    } finally {
      setBusy(false);
    }
  };

  const handleSubmitCallback = async () => {
    if (!session || !callbackUrl.trim()) return;
    setBusy(true);
    setErrorMessage(null);
    try {
      const completed = await extensionsApi.submitOAuthExtensionCallback(
        managerServiceBase,
        managementKey,
        session.session_id,
        { callback_url: callbackUrl.trim() }
      );
      // Immediately clear pasted callback URL from React state on success (never persisted to storage).
      setCallbackUrl('');
      setSession(completed);
      if (completed.status === 'completed') {
        clearTransientSecrets();
        onCredentialAdded();
      }
    } catch (err) {
      setErrorMessage(err instanceof Error ? err.message : '回调 URL 本地核验或换票失败');
    } finally {
      setBusy(false);
    }
  };

  const handleCancelSession = async () => {
    if (!session) return;
    stopPolling();
    setBusy(true);
    try {
      const cancelled = await extensionsApi.cancelOAuthExtensionSession(
        managerServiceBase,
        managementKey,
        session.session_id
      );
      setSession(cancelled);
      setCallbackUrl('');
    } catch (err) {
      setErrorMessage(err instanceof Error ? err.message : '取消会话失败');
    } finally {
      setBusy(false);
    }
  };

  const handleImportSubmit = async () => {
    if (!meta || !canImportOffline) return;
    setBusy(true);
    setErrorMessage(null);
    try {
      const isJsonMode = selectedImportMode === 'cli_json' || selectedImportMode === 'token_json';
      const isClientCredMode = selectedImportMode === 'client_credentials';

      const result = await extensionsApi.importOAuthExtensionCredential(
        managerServiceBase,
        managementKey,
        {
          provider: meta.id,
          mode: selectedImportMode,
          ...(!isJsonMode && !isClientCredMode && tokenInput.trim()
            ? { token: tokenInput.trim() }
            : {}),
          ...(isJsonMode && rawJsonInput.trim() ? { raw_json: rawJsonInput.trim() } : {}),
          ...(isClientCredMode
            ? {
                client_id: clientIdInput.trim(),
                client_secret: clientSecretInput.trim(),
              }
            : {}),
          ...(proxyUrlInput.trim() ? { proxy_url: proxyUrlInput.trim() } : {}),
          ...(labelInput.trim() ? { label: labelInput.trim() } : {}),
          ...(capability?.requires_enterprise_host && customHostInput.trim()
            ? {
                custom_host: customHostInput.trim(),
                allowed_hosts: parseAllowedHosts(),
              }
            : {}),
        }
      );
      // Immediately clear all sensitive inputs on success; NEVER write to browser storage.
      clearTransientSecrets();
      setImportResult(result);
      onCredentialAdded();
    } catch (err) {
      setErrorMessage(err instanceof Error ? err.message : '离线凭据导入失败');
    } finally {
      setBusy(false);
    }
  };

  const handleCopy = async (key: string, value: string) => {
    const ok = await copyToClipboard(value);
    if (!ok) return;
    setCopiedKey(key);
    window.setTimeout(() => setCopiedKey(null), 1500);
  };

  const handleClose = () => {
    stopPolling();
    clearTransientSecrets();
    onClose();
  };

  if (!open || !meta || !capability) {
    return (
      <Modal open={false} onClose={handleClose} title="" width={600}>
        {null}
      </Modal>
    );
  }

  return (
    <Modal open={open} onClose={handleClose} title={meta.displayName} width={620}>
      <div className={styles.dialogBody}>
        <div className={styles.regionRow}>
          <span className={styles.regionBadge}>{meta.regionLabel}</span>
          <span className={styles.domainHint}>{meta.domainHint}</span>
        </div>

        <p className={styles.description}>{meta.description}</p>
        {meta.billingIsolationNote ? (
          <div className={styles.noticeBox}>
            <IconInfo size={14} />
            <span>{meta.billingIsolationNote}</span>
          </div>
        ) : null}

        {/* Honest 8-Dimensional Capability Matrix */}
        <div className={styles.matrixBox} data-testid="capability-matrix">
          <div className={styles.matrixHeader}>
            <span>八维能力验证矩阵</span>
            <span>来源: {capability.evidence_source || 'unverified'}</span>
          </div>
          <div className={styles.matrixGrid}>
            {OAUTH_CAPABILITY_DIMENSIONS.map((dim) => {
              const status = normalizeCapabilityStatus(capability[dim]);
              const badgeClass =
                status === 'verified'
                  ? styles.capVerified
                  : status === 'unsupported'
                    ? styles.capUnsupported
                    : styles.capUnverified;
              const statusText =
                status === 'verified' ? '已验证' : status === 'unsupported' ? '不支持' : '未验证';
              return (
                <div key={dim} className={`${styles.capBadge} ${badgeClass}`} data-cap-dim={dim} data-cap-status={status}>
                  <span>{CAPABILITY_DIMENSION_LABELS[dim]}</span>
                  <span>{statusText}</span>
                </div>
              );
            })}
          </div>
          {capability.notes ? <span className={styles.fieldHint}>{capability.notes}</span> : null}
        </div>

        {!supported ? (
          <div className={styles.noticeBox} role="status">
            <IconInfo size={14} />
            <span>
              当前模式（Panel Lite 或未扩展官方 CPA v8）不支持 `/v8/management/extensions/oauth/*`
              受控接口，且严禁回退至已废弃的 `/v0` 接口。请连接已启用的 CPAMP Full + CLIProxyAPI v8 网关。
            </span>
          </div>
        ) : !writable ? (
          <div className={styles.noticeBox} role="status">
            <IconInfo size={14} />
            <span>
              当前网关处于只读或写冻结保护期（{readOnlyReason || 'read_only'}），暂不可发起写入操作。
            </span>
          </div>
        ) : null}

        {/* Mode Tabs strictly gated by verified capabilities */}
        <div className={styles.tabBar} role="tablist">
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'online'}
            className={`${styles.tabBtn} ${activeTab === 'online' ? styles.tabBtnActive : ''}`}
            disabled={!canStartOnline}
            onClick={() => setActiveTab('online')}
            data-testid="tab-online-oauth"
          >
            在线授权 {!loginVerified ? '(未验证)' : ''}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'import'}
            className={`${styles.tabBtn} ${activeTab === 'import' ? styles.tabBtnActive : ''}`}
            disabled={!canImportOffline}
            onClick={() => setActiveTab('import')}
            data-testid="tab-offline-import"
          >
            离线 PAT / CLI JSON 导入 {!importVerified ? '(未验证)' : ''}
          </button>
        </div>

        {errorMessage ? (
          <div className={styles.errorBox} role="alert">
            <IconInfo size={14} />
            <span>{errorMessage}</span>
          </div>
        ) : null}

        {/* Tab 1: Controlled Online OAuth */}
        {activeTab === 'online' && (
          <div className={styles.formStack}>
            {!canStartOnline ? (
              <div className={styles.noticeBox}>
                <IconInfo size={14} />
                <span>
                  该渠道的在线登录能力尚未通过验证或网关处于只读态，已关闭在线入口，不提供伪造登录表单。
                </span>
              </div>
            ) : (
              <>
                {availableFlows.length > 1 && !session ? (
                  <div className={styles.fieldGroup}>
                    <span className={styles.fieldLabel}>授权交互模式</span>
                    <div className={styles.modePills}>
                      {availableFlows.map((flow) => (
                        <button
                          key={flow}
                          type="button"
                          className={`${styles.modePill} ${selectedFlow === flow ? styles.modePillActive : ''}`}
                          onClick={() => setSelectedFlow(flow)}
                        >
                          {FLOW_LABELS[flow]}
                        </button>
                      ))}
                    </div>
                  </div>
                ) : null}

                {capability.requires_enterprise_host && !session ? (
                  <>
                    <div className={styles.fieldGroup}>
                      <label className={styles.fieldLabel} htmlFor="sub-custom-host">
                        企业私有域名 / SSO Host（可选）
                      </label>
                      <Input
                        id="sub-custom-host"
                        value={customHostInput}
                        onChange={(e) => setCustomHostInput(e.target.value)}
                        placeholder="https://sso.corp.example.com"
                      />
                    </div>
                    <div className={styles.fieldGroup}>
                      <label className={styles.fieldLabel} htmlFor="sub-allowed-hosts">
                        SSRF 白名单登记域名（逗号或空格分隔）
                      </label>
                      <Input
                        id="sub-allowed-hosts"
                        value={allowedHostsInput}
                        onChange={(e) => setAllowedHostsInput(e.target.value)}
                        placeholder="sso.corp.example.com"
                      />
                    </div>
                  </>
                ) : null}

                {!session ? (
                  <>
                    <div className={styles.fieldGroup}>
                      <label className={styles.fieldLabel} htmlFor="sub-online-label">
                        账号备注标签（可选）
                      </label>
                      <Input
                        id="sub-online-label"
                        value={labelInput}
                        onChange={(e) => setLabelInput(e.target.value)}
                        placeholder={`${meta.id} 主力账号`}
                      />
                    </div>
                    <div className={styles.actionRow}>
                      <Button
                        variant="primary"
                        size="sm"
                        loading={busy}
                        disabled={busy || !canStartOnline}
                        onClick={() => void handleStartSession()}
                        data-testid="start-controlled-oauth-btn"
                      >
                        <IconExternalLink size={14} />
                        <span>启动受控会话 ({selectedFlow === 'device' ? 'Device Code' : 'PKCE S256'})</span>
                      </Button>
                    </div>
                  </>
                ) : session.status === 'completed' ? (
                  <div className={styles.successBox} data-testid="oauth-session-completed">
                    <strong>授权成功并已持久化凭据</strong>
                    <span>Auth ID: {session.auth_id || session.file_name}</span>
                    <div className={styles.actionRow}>
                      <Button
                        variant="primary"
                        size="sm"
                        onClick={() => onNavigateAccounts(meta.id)}
                      >
                        查看已接入账号
                      </Button>
                      <Button variant="secondary" size="sm" onClick={handleClose}>
                        完成关闭
                      </Button>
                    </div>
                  </div>
                ) : (
                  <div className={styles.sessionBox}>
                    {session.flow === 'browser' && session.auth_url ? (
                      <>
                        <span className={styles.fieldLabel}>1. 在浏览器打开授权链接（PKCE S256）</span>
                        <div className={styles.urlPreview}>{session.auth_url}</div>
                        <div className={styles.actionRow}>
                          <Button
                            variant="primary"
                            size="sm"
                            onClick={() =>
                              window.open(session.auth_url, '_blank', 'noopener,noreferrer')
                            }
                          >
                            <IconExternalLink size={14} />
                            <span>打开授权页</span>
                          </Button>
                          <Button
                            variant="secondary"
                            size="sm"
                            onClick={() => void handleCopy('auth_url', session.auth_url!)}
                          >
                            {copiedKey === 'auth_url' ? <IconCheck size={13} /> : <IconCopy size={13} />}
                            <span>{copiedKey === 'auth_url' ? '已复制' : '复制链接'}</span>
                          </Button>
                        </div>

                        {session.redirect_uri ? (
                          <span className={styles.fieldHint}>
                            固定期望回调前缀：{session.redirect_uri}
                          </span>
                        ) : null}

                        <div className={styles.fieldGroup}>
                          <label className={styles.fieldLabel} htmlFor="sub-callback-paste">
                            2. 远程容器回调 URL 粘贴（纯本地解析，零出站请求，提交后自动清空）
                          </label>
                          <textarea
                            id="sub-callback-paste"
                            data-testid="remote-callback-input"
                            className={styles.textarea}
                            value={callbackUrl}
                            onChange={(e) => setCallbackUrl(e.target.value)}
                            placeholder="粘贴登录完成后浏览器地址栏的完整回调 URL（例如 http://127.0.0.1:.../callback?code=...&state=...）"
                          />
                        </div>
                        <div className={styles.actionRow}>
                          <Button
                            variant="primary"
                            size="sm"
                            loading={busy}
                            disabled={busy || !callbackUrl.trim()}
                            onClick={() => void handleSubmitCallback()}
                            data-testid="submit-remote-callback-btn"
                          >
                            提交回调 URL 完成绑定
                          </Button>
                          <Button
                            variant="ghost"
                            size="sm"
                            disabled={busy}
                            onClick={() => void handleCancelSession()}
                          >
                            取消会话
                          </Button>
                        </div>
                      </>
                    ) : null}

                    {session.flow === 'device' ? (
                      <>
                        <span className={styles.fieldLabel}>RFC 8628 设备码授权（自动退避轮询中）</span>
                        {session.user_code ? (
                          <div className={styles.actionRow}>
                            <span className={styles.codeDisplay}>{session.user_code}</span>
                            <Button
                              variant="secondary"
                              size="sm"
                              onClick={() => void handleCopy('user_code', session.user_code!)}
                            >
                              {copiedKey === 'user_code' ? <IconCheck size={13} /> : <IconCopy size={13} />}
                              <span>{copiedKey === 'user_code' ? '已复制' : '复制设备码'}</span>
                            </Button>
                          </div>
                        ) : null}
                        {session.verification_uri ? (
                          <div className={styles.actionRow}>
                            <Button
                              variant="primary"
                              size="sm"
                              onClick={() =>
                                window.open(
                                  session.verification_uri_complete || session.verification_uri,
                                  '_blank',
                                  'noopener,noreferrer'
                                )
                              }
                            >
                              <IconExternalLink size={14} />
                              <span>前往设备验证页</span>
                            </Button>
                            <LoadingSpinner size={14} />
                            <span className={styles.fieldHint}>
                              当前轮询间隔：{session.poll_interval_sec ?? 5}s（遇到 slow_down 自动 +5s）
                            </span>
                          </div>
                        ) : null}
                        <div className={styles.actionRow}>
                          <Button
                            variant="ghost"
                            size="sm"
                            disabled={busy}
                            onClick={() => void handleCancelSession()}
                          >
                            取消设备轮询
                          </Button>
                        </div>
                      </>
                    ) : null}
                  </div>
                )}
              </>
            )}
          </div>
        )}

        {/* Tab 2: Offline PAT / API Key / Enterprise Client Credentials / Local CLI JSON Import */}
        {activeTab === 'import' && (
          <div className={styles.formStack}>
            {!canImportOffline ? (
              <div className={styles.noticeBox}>
                <IconInfo size={14} />
                <span>
                  该渠道的离线导入能力尚未通过验证或网关处于只读态，已关闭导入表单。
                </span>
              </div>
            ) : importResult ? (
              <div className={styles.successBox} data-testid="offline-import-completed">
                <strong>离线凭据导入成功（输入已清空且未写入浏览器存储）</strong>
                <span>Auth ID: {importResult.auth_id}</span>
                {importResult.non_refreshable ? (
                  <span>刷新策略：静态 PAT / API Key（标记为不可自动刷新，零后台刷新请求）</span>
                ) : (
                  <span>刷新策略：已纳入跨进程文件锁 + Singleflight 自动续期</span>
                )}
                <div className={styles.actionRow}>
                  <Button
                    variant="primary"
                    size="sm"
                    onClick={() => onNavigateAccounts(meta.id)}
                  >
                    查看已导入账号
                  </Button>
                  <Button
                    variant="secondary"
                    size="sm"
                    onClick={() => {
                      setImportResult(null);
                      clearTransientSecrets();
                    }}
                  >
                    <IconRefreshCw size={13} />
                    <span>继续导入</span>
                  </Button>
                </div>
              </div>
            ) : (
              <>
                <div className={styles.fieldGroup}>
                  <span className={styles.fieldLabel}>导入凭据类型</span>
                  <div className={styles.modePills}>
                    {availableImportModes.map((mode) => (
                      <button
                        key={mode}
                        type="button"
                        className={`${styles.modePill} ${selectedImportMode === mode ? styles.modePillActive : ''}`}
                        onClick={() => setSelectedImportMode(mode)}
                        data-testid={`import-mode-${mode}`}
                      >
                        {IMPORT_MODE_LABELS[mode]}
                      </button>
                    ))}
                  </div>
                </div>

                {selectedImportMode === 'cli_json' || selectedImportMode === 'token_json' ? (
                  <div className={styles.fieldGroup}>
                    <label className={styles.fieldLabel} htmlFor="sub-import-json">
                      粘贴本地 CLI 凭据 JSON（{meta.cliJsonPathHint || '白名单字段自动清洗'}）
                    </label>
                    <textarea
                      id="sub-import-json"
                      data-testid="offline-json-input"
                      className={styles.textarea}
                      value={rawJsonInput}
                      onChange={(e) => setRawJsonInput(e.target.value)}
                      placeholder='{"access_token": "...", "refresh_token": "..."}'
                    />
                    <span className={styles.fieldHint}>
                      服务端按白名单严格清洗字段，提交成功后立即从内存清空，不写入 localStorage/sessionStorage。
                    </span>
                  </div>
                ) : selectedImportMode === 'client_credentials' ? (
                  <>
                    <div className={styles.fieldGroup}>
                      <label className={styles.fieldLabel} htmlFor="sub-client-id">
                        企业 OAuth 2.0 Client ID
                      </label>
                      <Input
                        id="sub-client-id"
                        data-testid="offline-client-id-input"
                        value={clientIdInput}
                        onChange={(e) => setClientIdInput(e.target.value)}
                        placeholder="client_id"
                      />
                    </div>
                    <div className={styles.fieldGroup}>
                      <label className={styles.fieldLabel} htmlFor="sub-client-secret">
                        企业 OAuth 2.0 Client Secret
                      </label>
                      <Input
                        id="sub-client-secret"
                        data-testid="offline-client-secret-input"
                        type="password"
                        value={clientSecretInput}
                        onChange={(e) => setClientSecretInput(e.target.value)}
                        placeholder="client_secret"
                      />
                      <span className={styles.fieldHint}>
                        过期时按 client_credentials 重新取码，不伪造 refresh_token。
                      </span>
                    </div>
                  </>
                ) : (
                  <div className={styles.fieldGroup}>
                    <label className={styles.fieldLabel} htmlFor="sub-import-token">
                      {meta.patEnvHint || '个人访问令牌 / 订阅密钥'}
                    </label>
                    <Input
                      id="sub-import-token"
                      data-testid="offline-token-input"
                      type="password"
                      value={tokenInput}
                      onChange={(e) => setTokenInput(e.target.value)}
                      placeholder="粘贴 PAT 或订阅密钥（导入后标记静态凭据、零刷新请求）"
                    />
                  </div>
                )}

                {capability.requires_enterprise_host ? (
                  <>
                    <div className={styles.fieldGroup}>
                      <label className={styles.fieldLabel} htmlFor="sub-import-host">
                        企业私有域名（可选，须 HTTPS 且在白名单登记）
                      </label>
                      <Input
                        id="sub-import-host"
                        value={customHostInput}
                        onChange={(e) => setCustomHostInput(e.target.value)}
                        placeholder="https://codebuddy.corp.example.com"
                      />
                    </div>
                    <div className={styles.fieldGroup}>
                      <label className={styles.fieldLabel} htmlFor="sub-import-allowed">
                        SSRF 允许域名列表（逗号或空格分隔）
                      </label>
                      <Input
                        id="sub-import-allowed"
                        value={allowedHostsInput}
                        onChange={(e) => setAllowedHostsInput(e.target.value)}
                        placeholder="codebuddy.corp.example.com"
                      />
                    </div>
                  </>
                ) : null}

                <div className={styles.fieldGroup}>
                  <label className={styles.fieldLabel} htmlFor="sub-import-label">
                    备注名称（可选）
                  </label>
                  <Input
                    id="sub-import-label"
                    value={labelInput}
                    onChange={(e) => setLabelInput(e.target.value)}
                    placeholder={`${meta.id} 凭据`}
                  />
                </div>

                <div className={styles.fieldGroup}>
                  <label className={styles.fieldLabel} htmlFor="sub-import-proxy">
                    专用代理 URL（可选）
                  </label>
                  <Input
                    id="sub-import-proxy"
                    value={proxyUrlInput}
                    onChange={(e) => setProxyUrlInput(e.target.value)}
                    placeholder="http://127.0.0.1:7890"
                  />
                </div>

                <div className={styles.actionRow}>
                  <Button
                    variant="primary"
                    size="sm"
                    loading={busy}
                    disabled={
                      busy ||
                      (selectedImportMode === 'cli_json' || selectedImportMode === 'token_json'
                        ? !rawJsonInput.trim()
                        : selectedImportMode === 'client_credentials'
                          ? !clientIdInput.trim() || !clientSecretInput.trim()
                          : !tokenInput.trim())
                    }
                    onClick={() => void handleImportSubmit()}
                    data-testid="submit-offline-import-btn"
                  >
                    一键导入凭据
                  </Button>
                  <Button variant="secondary" size="sm" onClick={handleClose}>
                    取消
                  </Button>
                </div>
              </>
            )}
          </div>
        )}
      </div>
    </Modal>
  );
}
