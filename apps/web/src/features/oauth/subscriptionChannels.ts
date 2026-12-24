import {
  OAUTH_CAPABILITY_DIMENSIONS,
  SUBSCRIPTION_CHANNEL_IDS,
  type OAuthCapabilityDimension,
  type OAuthCapabilityStatus,
  type OAuthChannelCapability,
  type OAuthExtensionFlow,
  type OAuthExtensionImportMode,
  type SubscriptionChannelId,
} from '@/types';
import iconQwen from '@/assets/icons/qwen.svg';

export interface SubscriptionChannelMeta {
  id: SubscriptionChannelId;
  displayName: string;
  region: 'cn' | 'global';
  regionLabel: string;
  domainHint: string;
  description: string;
  defaultFlows: OAuthExtensionFlow[];
  defaultImportModes: OAuthExtensionImportMode[];
  requiresEnterpriseHost: boolean;
  patEnvHint?: string;
  cliJsonPathHint?: string;
  billingIsolationNote?: string;
  icon?: string;
}

export const SUBSCRIPTION_CHANNEL_CATALOG: readonly SubscriptionChannelMeta[] = [
  {
    id: 'qoder-cn',
    displayName: 'Qoder (国内版)',
    region: 'cn',
    regionLabel: 'CN · 国内隔离',
    domainHint: 'qoder.cn / api.qoder.com.cn',
    description: '国内独立域会话、刷新锁、月度 Credits 主池与加油包查账，与国际版严格物理隔离。',
    defaultFlows: ['browser'],
    defaultImportModes: ['pat', 'cli_json', 'token_json'],
    requiresEnterpriseHost: false,
    patEnvHint: 'QODER_PERSONAL_ACCESS_TOKEN',
    cliJsonPathHint: 'Qoder 本地凭据 JSON',
  },
  {
    id: 'qoder-global',
    displayName: 'Qoder (国际版)',
    region: 'global',
    regionLabel: 'Global · 海外隔离',
    domainHint: 'qoder.com / api.qoder.com',
    description: '国际站独立会话、模型目录与 Credits + Add-on Packs 账本，不与国内版串域。',
    defaultFlows: ['browser'],
    defaultImportModes: ['pat', 'cli_json', 'token_json'],
    requiresEnterpriseHost: false,
    patEnvHint: 'QODER_PERSONAL_ACCESS_TOKEN',
    cliJsonPathHint: 'Qoder Global 本地凭据 JSON',
  },
  {
    id: 'qwencode',
    displayName: 'Qwen Code (通义灵码)',
    region: 'cn',
    regionLabel: 'CN · 编码订阅',
    domainHint: 'chat.qwen.ai / portal.qwen.ai',
    description: '支持 RFC 8628 Device Code 轮询、回调 URL 粘贴及 ~/.qwen/oauth_creds.json 导入续期。',
    defaultFlows: ['device', 'browser'],
    defaultImportModes: ['cli_json', 'token_json', 'pat'],
    requiresEnterpriseHost: false,
    patEnvHint: 'QWEN_CODE_TOKEN',
    cliJsonPathHint: '~/.qwen/oauth_creds.json',
    icon: iconQwen,
  },
  {
    id: 'glm-coding',
    displayName: 'GLM Coding (智谱编码)',
    region: 'cn',
    regionLabel: 'CN · Coding Plan',
    domainHint: 'open.bigmodel.cn/api/coding/paas/v4',
    description: '智谱 Coding Plan / CodeGeeX 编码订阅专属接入，严格隔离普通开放平台按量计费端点。',
    defaultFlows: ['browser'],
    defaultImportModes: ['pat', 'api_key', 'cli_json', 'token_json'],
    requiresEnterpriseHost: false,
    patEnvHint: 'GLM Coding Plan 订阅 Token',
    cliJsonPathHint: 'CodeGeeX / GLM CLI 凭据 JSON',
    billingIsolationNote: '仅请求 /api/coding/paas/v4 订阅端点，拦截普通 /api/paas/v4 按量路由。',
  },
  {
    id: 'workbuddy-cn',
    displayName: 'WorkBuddy (国内版)',
    region: 'cn',
    regionLabel: 'CN · internal 环境',
    domainHint: 'copilot.tencent.com (OneID)',
    description: '腾讯 WorkBuddy 国内环境（internal / 腾讯云 OneID），与海外账号体系严格物理隔离。',
    defaultFlows: ['device', 'browser'],
    defaultImportModes: ['api_key', 'pat', 'cli_json', 'token_json'],
    requiresEnterpriseHost: false,
    patEnvHint: 'CODEBUDDY_API_KEY (CN)',
    cliJsonPathHint: 'WorkBuddy CN 本地 CLI JSON',
  },
  {
    id: 'workbuddy-global',
    displayName: 'WorkBuddy (国际版)',
    region: 'global',
    regionLabel: 'Global · 海外隔离',
    domainHint: 'workbuddy.ai / codebuddy.ai',
    description: '腾讯 WorkBuddy 国际环境独立海外账号体系与模型目录，禁止跨入国内域。',
    defaultFlows: ['device', 'browser'],
    defaultImportModes: ['api_key', 'pat', 'cli_json', 'token_json'],
    requiresEnterpriseHost: false,
    patEnvHint: 'CODEBUDDY_API_KEY (Global)',
    cliJsonPathHint: 'WorkBuddy Global 本地 CLI JSON',
  },
  {
    id: 'codebuddy-cn',
    displayName: 'CodeBuddy (国内 / 企业版)',
    region: 'cn',
    regionLabel: 'CN · 企业私有化支持',
    domainHint: 'copilot.tencent.com 或已登记企业域名',
    description: '支持 API Key、Device Code、企业 OAuth 2.0 Client Credentials（按需取码不伪造 RT）及 SSRF 白名单企业域名。',
    defaultFlows: ['device', 'browser'],
    defaultImportModes: ['api_key', 'client_credentials', 'cli_json', 'token_json'],
    requiresEnterpriseHost: true,
    patEnvHint: 'CODEBUDDY_API_KEY',
    cliJsonPathHint: 'CodeBuddy IDE / CLI 本地凭据 JSON',
  },
  {
    id: 'trae-cn',
    displayName: 'Trae (国内版)',
    region: 'cn',
    regionLabel: 'CN · 支持企业 SSO',
    domainHint: 'trae.cn 或已登记 TRAECLI_HOST',
    description: '支持 trae.cn 及企业白名单 SSO 回调粘贴、TRAECLI_PERSONAL_ACCESS_TOKEN 与 ~/.trae/cli 导入。',
    defaultFlows: ['browser'],
    defaultImportModes: ['pat', 'cli_json', 'token_json'],
    requiresEnterpriseHost: true,
    patEnvHint: 'TRAECLI_PERSONAL_ACCESS_TOKEN',
    cliJsonPathHint: '~/.trae/cli 本地凭据 JSON',
  },
] as const;

export const SUBSCRIPTION_CHANNEL_MAP: Record<SubscriptionChannelId, SubscriptionChannelMeta> =
  Object.fromEntries(SUBSCRIPTION_CHANNEL_CATALOG.map((item) => [item.id, item])) as Record<
    SubscriptionChannelId,
    SubscriptionChannelMeta
  >;

export const CAPABILITY_DIMENSION_LABELS: Record<OAuthCapabilityDimension, string> = {
  login: '登录',
  import: '导入',
  refresh: '刷新',
  models: '模型',
  inference: '推理',
  streaming: '流式',
  quota: '查账',
  groupable: '分组',
};

export function normalizeCapabilityStatus(value: unknown): OAuthCapabilityStatus {
  const normalized = String(value ?? '')
    .trim()
    .toLowerCase();
  if (normalized === 'verified') return 'verified';
  if (normalized === 'unsupported') return 'unsupported';
  return 'unverified';
}

export function buildUnverifiedCapability(meta: SubscriptionChannelMeta): OAuthChannelCapability {
  return {
    login: 'unverified',
    import: 'unverified',
    refresh: 'unverified',
    models: 'unverified',
    inference: 'unverified',
    streaming: 'unverified',
    quota: 'unverified',
    groupable: 'unverified',
    region: meta.region,
    display_name: meta.displayName,
    flows: [],
    import_modes: [],
    requires_enterprise_host: meta.requiresEnterpriseHost,
    evidence_source: 'unverified',
  };
}

/**
 * Merges static card metadata with the live 8-dimensional capability matrix reported by
 * `/api/v2/extensions/oauth/channels`. Missing or unverified dimensions stay strictly `'unverified'`.
 */
export function resolveSubscriptionChannelCapability(
  meta: SubscriptionChannelMeta,
  liveChannels?: Record<string, OAuthChannelCapability> | null
): OAuthChannelCapability {
  const live = liveChannels?.[meta.id];
  if (!live) {
    return buildUnverifiedCapability(meta);
  }
  return {
    login: normalizeCapabilityStatus(live.login),
    import: normalizeCapabilityStatus(live.import),
    refresh: normalizeCapabilityStatus(live.refresh),
    models: normalizeCapabilityStatus(live.models),
    inference: normalizeCapabilityStatus(live.inference),
    streaming: normalizeCapabilityStatus(live.streaming),
    quota: normalizeCapabilityStatus(live.quota),
    groupable: normalizeCapabilityStatus(live.groupable),
    region: live.region || meta.region,
    display_name: live.display_name || meta.displayName,
    flows: Array.isArray(live.flows) && live.flows.length > 0 ? live.flows : meta.defaultFlows,
    import_modes:
      Array.isArray(live.import_modes) && live.import_modes.length > 0
        ? live.import_modes
        : meta.defaultImportModes,
    requires_enterprise_host:
      typeof live.requires_enterprise_host === 'boolean'
        ? live.requires_enterprise_host
        : meta.requiresEnterpriseHost,
    notes: live.notes,
    evidence_source: live.evidence_source,
  };
}

export function countVerifiedDimensions(cap: OAuthChannelCapability): number {
  return OAUTH_CAPABILITY_DIMENSIONS.filter(
    (dim) => normalizeCapabilityStatus(cap[dim]) === 'verified'
  ).length;
}

export function isSubscriptionChannelId(value: string): value is SubscriptionChannelId {
  return (SUBSCRIPTION_CHANNEL_IDS as readonly string[]).includes(value.trim().toLowerCase());
}
