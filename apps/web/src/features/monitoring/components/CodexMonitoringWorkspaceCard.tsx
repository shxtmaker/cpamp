import { useState } from 'react';
import { useTranslation } from 'react-i18next';
import { isPanelLiteRuntime } from '@/components/codex';
import { IconActivity, IconClock } from '@/components/ui/icons';
import { CodexActivationPanel } from './CodexActivationPanel';
import { CodexDegradationConsole } from './CodexDegradationConsole';
import styles from './CodexMonitoringWorkspaceCard.module.scss';

export interface CodexMonitoringWorkspaceCardProps {
  managerServiceAvailable: boolean;
  managerServiceBase: string;
  managementKey?: string;
  defaultOpenTab?: 'none' | 'activation' | 'degradation';
}

export function CodexMonitoringWorkspaceCard({
  managerServiceAvailable,
  managerServiceBase,
  managementKey,
  defaultOpenTab = 'none',
}: CodexMonitoringWorkspaceCardProps) {
  const { t } = useTranslation();
  const [activeTab, setActiveTab] = useState<'none' | 'activation' | 'degradation'>(defaultOpenTab);

  // Panel Lite 下严格隐藏且零 API 请求
  if (!managerServiceAvailable || !managerServiceBase || isPanelLiteRuntime()) {
    return null;
  }

  return (
    <section
      className={styles.wrapper}
      data-testid="monitoring-codex-ops-section"
      aria-label={t('codex_ext.workspace_title', {
        defaultValue: 'Codex 5h 智能激活与 GPT 降智巡检',
      })}
    >
      <div className={styles.header}>
        <div className={styles.heading}>
          <h3>
            <IconActivity size={15} />
            {t('codex_ext.workspace_title', {
              defaultValue: 'Codex 5h 智能激活与 GPT 降智巡检',
            })}
          </h3>
          <p>
            {t('codex_ext.workspace_subtitle', {
              defaultValue:
                '管理 Codex Plus 5h 四模式激活调度、单账号策略与跳过日志，以及 GPT 被动流观测与主动双探针批量巡检。',
            })}
          </p>
        </div>

        <div className={styles.tabBar} role="tablist" aria-label="Codex 运维模块">
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'activation'}
            data-testid="codex-ops-tab-activation"
            className={`${styles.tabBtn} ${activeTab === 'activation' ? styles.tabBtnActive : ''}`}
            onClick={() =>
              setActiveTab((prev) => (prev === 'activation' ? 'none' : 'activation'))
            }
          >
            <IconClock size={13} />{' '}
            {t('codex_ext.tab_activation_panel', { defaultValue: '5h 智能激活' })}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={activeTab === 'degradation'}
            data-testid="codex-ops-tab-degradation"
            className={`${styles.tabBtn} ${
              activeTab === 'degradation' ? styles.tabBtnActive : ''
            }`}
            onClick={() =>
              setActiveTab((prev) => (prev === 'degradation' ? 'none' : 'degradation'))
            }
          >
            <IconActivity size={13} />{' '}
            {t('codex_ext.tab_degradation_console', { defaultValue: 'GPT 降智巡检' })}
          </button>
        </div>
      </div>

      {activeTab === 'activation' ? (
        <CodexActivationPanel
          managerServiceAvailable={managerServiceAvailable}
          managerServiceBase={managerServiceBase}
          managementKey={managementKey}
        />
      ) : null}

      {activeTab === 'degradation' ? (
        <CodexDegradationConsole
          managerServiceAvailable={managerServiceAvailable}
          managerServiceBase={managerServiceBase}
          managementKey={managementKey}
        />
      ) : null}
    </section>
  );
}
