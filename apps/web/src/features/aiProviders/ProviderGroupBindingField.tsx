import { useTranslation } from 'react-i18next';
import { SelectionCheckbox } from '@/components/ui/SelectionCheckbox';
import { IconModelCluster } from '@/components/ui/icons';
import type { ProviderGroupConfig } from '@/types';
import styles from './ProviderGroupBindingField.module.scss';

export interface ProviderGroupBindingFieldProps {
  visible: boolean;
  availableGroups: ProviderGroupConfig[];
  selectedGroupIds: string[];
  onChange: (nextGroupIds: string[]) => void;
  loading?: boolean;
  disabled?: boolean;
}

export function ProviderGroupBindingField({
  visible,
  availableGroups,
  selectedGroupIds,
  onChange,
  loading = false,
  disabled = false,
}: ProviderGroupBindingFieldProps) {
  const { t } = useTranslation();

  if (!visible) {
    return null;
  }

  const toggleGroup = (groupId: string, checked: boolean) => {
    const next = new Set(selectedGroupIds);
    if (checked) {
      next.add(groupId);
    } else {
      next.delete(groupId);
    }
    onChange(Array.from(next));
  };

  return (
    <section className={styles.card} data-testid="provider-group-binding-field">
      <div className={styles.header}>
        <div className={styles.heading}>
          <IconModelCluster size={15} />
          <h4>{t('ai_providers.provider_groups_binding_title', { defaultValue: '所属分组' })}</h4>
        </div>
      </div>

      <p className={styles.hint}>
        {t('ai_providers.provider_groups_binding_hint', {
          defaultValue: '选择该提供商所属的供应商分组；保存时将携带静态 ID 单事务原子提交绑定。',
        })}
      </p>

      {loading ? (
        <p className={styles.emptyHint}>{t('common.loading')}</p>
      ) : availableGroups.length === 0 ? (
        <p className={styles.emptyHint}>
          {t('ai_providers.provider_groups_binding_empty', {
            defaultValue: '尚未创建分组，可在列表工具栏点击「分组管理」新建分组。',
          })}
        </p>
      ) : (
        <div className={styles.optionsGrid} role="group">
          {availableGroups.map((group) => {
            const checked = selectedGroupIds.includes(group.id);
            return (
              <div
                key={group.id}
                className={`${styles.optionChip} ${checked ? styles.optionChipSelected : ''}`}
              >
                <SelectionCheckbox
                  checked={checked}
                  disabled={disabled}
                  onChange={(nextChecked) => toggleGroup(group.id, nextChecked)}
                  label={group.name ? `${group.name} (${group.id})` : group.id}
                  ariaLabel={group.name || group.id}
                />
                {group.strategy && (
                  <span className={styles.strategyTag}>{group.strategy}</span>
                )}
              </div>
            );
          })}
        </div>
      )}
    </section>
  );
}
