import { useMemo } from 'react';
import { useTranslation } from 'react-i18next';
import { DrawerNotice, type DrawerNoticeTone } from '@/components/common/WorkspaceDrawer';
import type { HeaderEntry } from '@/utils/headers';
import {
  resolveSubscriptionSessionHeaderStatus,
  type SubscriptionHeaderOverrideState,
} from '@/utils/subscriptionSessionHeader';

export interface SubscriptionSessionHeaderNoticeProps {
  /** Active only when CPA reports the `subscription_session_headers_v1` capability. */
  enabled: boolean;
  baseUrl?: string | null;
  providerHeaders?: HeaderEntry[] | Record<string, string | undefined | null> | null;
  apiKeyEntries?: ReadonlyArray<{ headers?: Record<string, string> | null }> | null;
  /** Mirrors `key_headers_v1` capability so per-key headers are evaluated only when active. */
  includeKeyHeaders?: boolean;
  className?: string;
  testId?: string;
}

const STATE_TONE_MAP: Record<SubscriptionHeaderOverrideState, DrawerNoticeTone> = {
  auto: 'info',
  static: 'neutral',
  dynamic: 'warning',
  invalid: 'danger',
};

const formatKeyIndexList = (indexes: readonly number[]): string =>
  indexes.map((index) => `#${index}`).join(', ');

export function SubscriptionSessionHeaderNotice({
  enabled,
  baseUrl,
  providerHeaders,
  apiKeyEntries,
  includeKeyHeaders = true,
  className,
  testId = 'subscription-session-header-notice',
}: SubscriptionSessionHeaderNoticeProps) {
  const { t } = useTranslation();

  const status = useMemo(() => {
    if (!enabled) return null;
    return resolveSubscriptionSessionHeaderStatus({
      baseUrl,
      providerHeaders,
      apiKeyEntries,
      includeKeyHeaders,
    });
  }, [apiKeyEntries, baseUrl, enabled, includeKeyHeaders, providerHeaders]);

  if (!status) {
    return null;
  }

  const headerName = status.target.headerName;
  const tone = STATE_TONE_MAP[status.state];
  const role = status.state === 'invalid' || status.state === 'dynamic' ? 'alert' : 'status';

  let title = '';
  let description = '';

  if (status.state === 'auto') {
    title = t('ai_providers.subscription_session_header_auto_title', {
      header: headerName,
      defaultValue: `会话头已自动适配（${headerName}）`,
    });
    description = t('ai_providers.subscription_session_header_auto_desc', {
      header: headerName,
      defaultValue: `${headerName} 当前保持留空，系统将按会话与凭证自动派生并注入稳定会话头，无需手动填写。`,
    });
  } else if (status.state === 'static') {
    title = t('ai_providers.subscription_session_header_static_title', {
      header: headerName,
      defaultValue: `已由自定义静态请求头覆盖（${headerName}）`,
    });
    if (status.hasPerKeyOverride && status.staticKeyIndexes.length > 0) {
      const keys = formatKeyIndexList(status.staticKeyIndexes);
      description = t('ai_providers.subscription_session_header_static_keys_desc', {
        header: headerName,
        keys,
        defaultValue: `密钥 ${keys} 已配置自定义静态 ${headerName} 并覆盖自动适配，这些密钥下的所有对话将共用同一个会话 ID。`,
      });
    } else {
      description = t('ai_providers.subscription_session_header_static_desc', {
        header: headerName,
        defaultValue: `当前自定义静态 ${headerName} 将覆盖自动适配，该提供商下的所有对话将共用同一个会话 ID。`,
      });
    }
  } else if (status.state === 'dynamic') {
    title = t('ai_providers.subscription_session_header_dynamic_title', {
      header: headerName,
      defaultValue: `动态变量覆盖了目标会话头（${headerName}）`,
    });
    if (status.hasPerKeyOverride && status.dynamicKeyIndexes.length > 0) {
      const keys = formatKeyIndexList(status.dynamicKeyIndexes);
      description = t('ai_providers.subscription_session_header_dynamic_keys_desc', {
        header: headerName,
        keys,
        defaultValue: `密钥 ${keys} 的 ${headerName} 使用了动态变量（$CPA-SESSION-ID 或 $<Header>）。$CPA-SESSION-ID 会直接代入含 header: / claude: 等内部前缀的原始亲和 ID，绕过 ses_/UUID 格式化与凭证隔离，且在无会话信号时会被省略；建议将 ${headerName} 留空改用自动适配。`,
      });
    } else {
      description = t('ai_providers.subscription_session_header_dynamic_desc', {
        header: headerName,
        defaultValue: `${headerName} 使用了动态变量（$CPA-SESSION-ID 或 $<Header>）。$CPA-SESSION-ID 会直接代入含 header: / claude: 等内部前缀的原始亲和 ID，绕过 ses_/UUID 格式化与凭证隔离，且在无会话信号时会被省略；建议将 ${headerName} 留空改用自动适配。`,
      });
    }
  } else {
    title = t('ai_providers.subscription_session_header_invalid_title', {
      header: headerName,
      defaultValue: `显式配置的会话头值无效（${headerName}）`,
    });
    if (status.hasPerKeyOverride && status.invalidKeyIndexes.length > 0) {
      const keys = formatKeyIndexList(status.invalidKeyIndexes);
      description = t('ai_providers.subscription_session_header_invalid_keys_desc', {
        header: headerName,
        keys,
        defaultValue: `密钥 ${keys} 显式配置的 ${headerName} 值无效（空值/纯空白、null、undefined、超过 256 字符或包含控制/非 ASCII 字符），上游将返回 HTTP 400 错误。请清空以恢复自动适配或填写有效 ASCII 值。`,
      });
    } else {
      description = t('ai_providers.subscription_session_header_invalid_desc', {
        header: headerName,
        defaultValue: `当前显式配置的 ${headerName} 值无效（空值/纯空白、null、undefined、超过 256 字符或包含控制/非 ASCII 字符），上游将返回 HTTP 400 错误。请清空以恢复自动适配或填写有效 ASCII 值。`,
      });
    }
  }

  return (
    <DrawerNotice tone={tone} role={role} title={title} testId={testId} className={className}>
      <p
        data-subscription-header-state={status.state}
        data-subscription-header-provider={status.target.provider}
        data-subscription-header-name={headerName}
      >
        {description}
      </p>
    </DrawerNotice>
  );
}
