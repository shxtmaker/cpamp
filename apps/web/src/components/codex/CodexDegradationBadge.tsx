import type { MouseEvent } from 'react';
import { useTranslation } from 'react-i18next';
import type {
  CodexDegradationBadge as CodexDegradationBadgeType,
  CodexTargetDegradationSummary,
} from '@/types';
import { resolveDegradationBadgeInfo, type SemanticTone } from './codexFormatters';
import styles from './CodexDegradationBadge.module.scss';

export interface CodexDegradationBadgeProps {
  summary?: CodexTargetDegradationSummary | null;
  badge?: CodexDegradationBadgeType;
  badgeReason?: string;
  suppressedReason?: string;
  compact?: boolean;
  showUnknown?: boolean;
  onClick?: (event: MouseEvent<HTMLButtonElement>) => void;
  className?: string;
}

const toneClassMap: Record<SemanticTone, string> = {
  success: styles.toneSuccess,
  warning: styles.toneWarning,
  danger: styles.toneDanger,
  info: styles.toneInfo,
  neutral: styles.toneNeutral,
};

export function CodexDegradationBadge({
  summary,
  badge,
  badgeReason,
  suppressedReason,
  compact = false,
  showUnknown = true,
  onClick,
  className,
}: CodexDegradationBadgeProps) {
  const { t } = useTranslation();
  const resolved = resolveDegradationBadgeInfo(summary, t, {
    badge,
    badgeReason,
    suppressedReason,
  });

  if (!showUnknown && resolved.state === 'unknown') {
    return null;
  }

  const classes = [
    styles.badge,
    compact ? styles.compact : '',
    toneClassMap[resolved.tone],
    onClick ? styles.clickable : '',
    className ?? '',
  ]
    .filter(Boolean)
    .join(' ');

  if (onClick) {
    return (
      <button
        type="button"
        className={classes}
        title={resolved.tooltip}
        aria-label={resolved.tooltip}
        data-testid="codex-degradation-badge"
        data-badge-state={resolved.state}
        onClick={(event) => {
          event.stopPropagation();
          onClick(event);
        }}
      >
        <span className={styles.dot} aria-hidden="true" />
        <span className={styles.label}>{resolved.label}</span>
      </button>
    );
  }

  return (
    <span
      className={classes}
      title={resolved.tooltip}
      data-testid="codex-degradation-badge"
      data-badge-state={resolved.state}
    >
      <span className={styles.dot} aria-hidden="true" />
      <span className={styles.label}>{resolved.label}</span>
    </span>
  );
}
