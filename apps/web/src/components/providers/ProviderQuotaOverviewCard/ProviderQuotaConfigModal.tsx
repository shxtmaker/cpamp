import { useEffect, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { Button } from '@/components/ui/Button';
import { Input } from '@/components/ui/Input';
import { Modal } from '@/components/ui/Modal';
import { Select } from '@/components/ui/Select';
import { ToggleSwitch } from '@/components/ui/ToggleSwitch';
import { extensionsApi } from '@/services/api/extensions';
import { useNotificationStore } from '@/stores';
import type { ProviderQuotaConfig, ProviderQuotaSource } from '@/types';
import { QUOTA_SOURCE_LABELS } from './quotaFormatters';
import styles from './ProviderQuotaOverviewCard.module.scss';

export interface ProviderQuotaConfigModalProps {
  open: boolean;
  onClose: () => void;
  managerServiceBase: string;
  managementKey: string;
  targetKind: 'provider' | 'key' | 'oauth_pool' | 'auth';
  targetId: string;
  providerLabel: string;
  writable: boolean;
  onSaved?: (config: ProviderQuotaConfig) => void;
}

const SOURCE_OPTIONS: Array<{ value: ProviderQuotaSource; label: string }> = [
  'auto',
  'disabled',
  'deepseek',
  'siliconflow',
  'moonshot',
  'openrouter',
  'openrouter-account',
  'opencode',
  'opencode-allowance',
  'commandcode',
  'fireworks',
  'opendesign',
  'newapi-token',
  'newapi-user',
  'zhipu',
  'subscription',
].map((value) => ({
  value: value as ProviderQuotaSource,
  label: QUOTA_SOURCE_LABELS[value] ?? value,
}));

const SOURCES_WITH_INDEPENDENT_SECRET = new Set([
  'openrouter-account',
  'opendesign',
  'newapi-user',
  'zhipu',
]);

const buildDefaultConfig = (
  targetKind: 'provider' | 'key' | 'oauth_pool' | 'auth',
  targetId: string
): ProviderQuotaConfig => ({
  target_kind: targetKind,
  target_id: targetId,
  source: 'auto',
  enabled: false,
  poll_interval_sec: 300,
  auto_action: 'none',
  threshold: {
    consecutive_samples: 2,
  },
});

export function ProviderQuotaConfigModal({
  open,
  onClose,
  managerServiceBase,
  managementKey,
  targetKind,
  targetId,
  providerLabel,
  writable,
  onSaved,
}: ProviderQuotaConfigModalProps) {
  const { t } = useTranslation();
  const showNotification = useNotificationStore((state) => state.showNotification);

  const [loading, setLoading] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const [config, setConfig] = useState<ProviderQuotaConfig>(() =>
    buildDefaultConfig(targetKind, targetId)
  );
  const [secretInput, setSecretInput] = useState('');

  useEffect(() => {
    if (!open || !managerServiceBase || !targetId) return;
    const controller = new AbortController();
    setLoading(true);
    setError('');
    setSecretInput('');

    extensionsApi
      .getQuotaConfig(
        managerServiceBase,
        managementKey,
        { target_kind: targetKind, target_id: targetId },
        controller.signal
      )
      .then((loaded) => {
        if (controller.signal.aborted) return;
        setConfig(loaded ?? buildDefaultConfig(targetKind, targetId));
      })
      .catch((err: unknown) => {
        if (controller.signal.aborted) return;
        setError(err instanceof Error ? err.message : String(err ?? ''));
        setConfig(buildDefaultConfig(targetKind, targetId));
      })
      .finally(() => {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      });

    return () => controller.abort();
  }, [managementKey, managerServiceBase, open, targetId, targetKind]);

  const handleSave = async () => {
    if (!writable || saving) return;
    const clampedInterval = Math.min(3600, Math.max(30, Math.trunc(config.poll_interval_sec || 300)));
    const trimmedSecret = secretInput.trim();
    const resolvedSource = String(config.source || 'auto').trim() || 'auto';
    setSaving(true);
    setError('');
    try {
      let secretRefId =
        'secret_ref_id' in config &&
        typeof (config as { secret_ref_id?: string }).secret_ref_id === 'string'
          ? (config as { secret_ref_id?: string }).secret_ref_id
          : undefined;
      let secretMeta: { has_secret: boolean; secret_updated_at_ms?: number } | null = null;

      if (trimmedSecret) {
        // 先单独写入 AES-256-GCM 独立凭据库；保存失败时显式报错，绝不静默吞错。
        const savedSecret = await extensionsApi.saveQuotaSecret(managerServiceBase, managementKey, {
          target_id: targetId,
          source: resolvedSource,
          secret: trimmedSecret,
          ...(secretRefId ? { secret_ref_id: secretRefId } : {}),
        });
        if (savedSecret?.secret_ref_id) {
          secretRefId = savedSecret.secret_ref_id;
        }
        secretMeta = {
          has_secret: Boolean(savedSecret?.has_secret ?? true),
          secret_updated_at_ms: savedSecret?.secret_updated_at_ms,
        };
      }

      const payload = {
        ...config,
        target_kind: targetKind,
        target_id: targetId,
        source: resolvedSource,
        poll_interval_sec: clampedInterval,
        ...(secretRefId ? { secret_ref_id: secretRefId } : {}),
      };
      const saved = await extensionsApi.saveQuotaConfig(managerServiceBase, managementKey, payload);
      const mergedSaved: ProviderQuotaConfig = secretMeta
        ? {
            ...saved,
            has_secret: saved.has_secret || secretMeta.has_secret,
            secret_updated_at_ms: saved.secret_updated_at_ms ?? secretMeta.secret_updated_at_ms,
          }
        : saved;

      showNotification(
        t('ai_providers.quota_config_saved', { defaultValue: '额度配置已保存' }),
        'success'
      );
      onSaved?.(mergedSaved);
      onClose();
    } catch (err: unknown) {
      const message = err instanceof Error ? err.message : String(err ?? '');
      setError(message);
      showNotification(
        `${t('notification.update_failed', { defaultValue: '更新失败' })}: ${message}`,
        'error'
      );
    } finally {
      setSaving(false);
    }
  };

  const showSecretSection = SOURCES_WITH_INDEPENDENT_SECRET.has(String(config.source));
  const controlsDisabled = loading || saving || !writable;

  return (
    <Modal
      open={open}
      onClose={onClose}
      title={t('ai_providers.quota_config_modal_title', {
        name: providerLabel,
        defaultValue: `额度与积分配置 · ${providerLabel}`,
      })}
      width={560}
      footer={
        <>
          <Button variant="secondary" size="sm" onClick={onClose} disabled={saving}>
            {t('common.cancel')}
          </Button>
          <Button
            variant="primary"
            size="sm"
            data-testid="quota-config-save-btn"
            onClick={() => void handleSave()}
            loading={saving}
            disabled={controlsDisabled}
          >
            {t('common.save')}
          </Button>
        </>
      }
    >
      <div className={styles.modalBody}>
        {error && (
          <div className={styles.modalError} role="alert">
            {error}
          </div>
        )}

        <div className={styles.modalGridTwo}>
          <div className="form-group">
            <label>{t('ai_providers.quota_config_source_label', { defaultValue: '查账来源模板' })}</label>
            <Select
              value={String(config.source || 'auto')}
              options={SOURCE_OPTIONS}
              onChange={(source) => setConfig((prev) => ({ ...prev, source }))}
              disabled={controlsDisabled}
              ariaLabel={t('ai_providers.quota_config_source_label', { defaultValue: '查账来源模板' })}
            />
          </div>

          <div className="form-group">
            <label>{t('ai_providers.quota_config_auto_action_label', { defaultValue: '耗尽自动处置' })}</label>
            <Select
              value={config.auto_action}
              options={[
                {
                  value: 'none',
                  label: t('ai_providers.quota_action_none', { defaultValue: '仅展示（默认只读）' }),
                },
                {
                  value: 'deprioritize',
                  label: t('ai_providers.quota_action_deprioritize', { defaultValue: '软降权（保底可用）' }),
                },
                {
                  value: 'cooldown',
                  label: t('ai_providers.quota_action_cooldown', { defaultValue: '冷却切走（有替代时）' }),
                },
              ]}
              onChange={(autoAction) =>
                setConfig((prev) => ({
                  ...prev,
                  auto_action: autoAction as ProviderQuotaConfig['auto_action'],
                }))
              }
              disabled={controlsDisabled}
              ariaLabel={t('ai_providers.quota_config_auto_action_label', { defaultValue: '耗尽自动处置' })}
            />
          </div>
        </div>

        <div className={styles.modalGridTwo}>
          <div className="form-group">
            <label>{t('ai_providers.quota_config_polling_label', { defaultValue: '后台轮询' })}</label>
            <ToggleSwitch
              size="sm"
              checked={config.enabled}
              onChange={(enabled) => setConfig((prev) => ({ ...prev, enabled }))}
              disabled={controlsDisabled}
              label={
                config.enabled
                  ? t('common.enabled', { defaultValue: '已开启' })
                  : t('common.disabled', { defaultValue: '未开启' })
              }
            />
          </div>

          <Input
            label={t('ai_providers.quota_config_interval_label', { defaultValue: '轮询间隔（秒，30-3600）' })}
            type="number"
            min={30}
            max={3600}
            value={config.poll_interval_sec ?? 300}
            onChange={(e) => {
              const parsed = Number(e.target.value);
              setConfig((prev) => ({
                ...prev,
                poll_interval_sec: Number.isFinite(parsed) ? parsed : 300,
              }));
            }}
            disabled={controlsDisabled}
          />
        </div>

        <div className={styles.modalGridTwo}>
          <Input
            label={t('ai_providers.quota_config_min_remaining', { defaultValue: '触发阈值（最低剩余）' })}
            placeholder="0"
            value={config.threshold?.min_remaining ?? ''}
            onChange={(e) =>
              setConfig((prev) => ({
                ...prev,
                threshold: {
                  ...prev.threshold,
                  min_remaining: e.target.value.trim() || undefined,
                },
              }))
            }
            disabled={controlsDisabled}
          />
          <Input
            label={t('ai_providers.quota_config_recovery_remaining', { defaultValue: '恢复滞回阈值' })}
            placeholder="5"
            value={config.threshold?.recovery_remaining ?? ''}
            onChange={(e) =>
              setConfig((prev) => ({
                ...prev,
                threshold: {
                  ...prev.threshold,
                  recovery_remaining: e.target.value.trim() || undefined,
                },
              }))
            }
            disabled={controlsDisabled}
          />
        </div>

        <div className={styles.modalGridTwo}>
          <Input
            label={t('ai_providers.quota_config_account_id', { defaultValue: 'Account / User ID（可选）' })}
            value={config.account_id ?? ''}
            onChange={(e) =>
              setConfig((prev) => ({ ...prev, account_id: e.target.value.trim() || undefined }))
            }
            disabled={controlsDisabled}
          />
          <Input
            label={t('ai_providers.quota_config_workspace_id', { defaultValue: 'Workspace ID（可选）' })}
            value={config.workspace_id ?? ''}
            onChange={(e) =>
              setConfig((prev) => ({ ...prev, workspace_id: e.target.value.trim() || undefined }))
            }
            disabled={controlsDisabled}
          />
        </div>

        <Input
          label={t('ai_providers.quota_config_custom_endpoint', { defaultValue: '自定义站点 Base URL（仅已登记域名）' })}
          placeholder="https://relay.example.com"
          value={config.custom_endpoint ?? ''}
          onChange={(e) =>
            setConfig((prev) => ({ ...prev, custom_endpoint: e.target.value.trim() || undefined }))
          }
          disabled={controlsDisabled}
        />

        {showSecretSection && (
          <div className="form-group">
            <Input
              data-testid="quota-config-secret-input"
              label={t('ai_providers.quota_config_secret_label', {
                defaultValue: '独立查账凭据（AES-256-GCM 加密存储，只写不回显）',
              })}
              type="password"
              autoComplete="new-password"
              placeholder={
                config.has_secret
                  ? t('ai_providers.quota_config_secret_configured_placeholder', {
                      defaultValue: '已配置，留空保持不变，输入新值将覆盖',
                    })
                  : t('ai_providers.quota_config_secret_placeholder', {
                      defaultValue: '输入 Management Key / Access Token / Cookie',
                    })
              }
              value={secretInput}
              onChange={(e) => setSecretInput(e.target.value)}
              disabled={controlsDisabled}
            />
            {config.has_secret && (
              <p className={styles.secretMeta}>
                {t('ai_providers.quota_config_secret_status', {
                  updatedAt: config.secret_updated_at_ms
                    ? new Date(config.secret_updated_at_ms).toLocaleString()
                    : '—',
                  defaultValue: `已加密配置 · 更新于 ${
                    config.secret_updated_at_ms
                      ? new Date(config.secret_updated_at_ms).toLocaleString()
                      : '—'
                  }`,
                })}
              </p>
            )}
          </div>
        )}
      </div>
    </Modal>
  );
}
