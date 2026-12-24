import { useCallback, useState } from 'react';
import { useTranslation } from 'react-i18next';
import { extensionsApi } from '@/services/api/extensions';
import { useAuthStore, useNotificationStore } from '@/stores';
import type {
  CodexProbeBudgetPreviewResponse,
  CodexProbeRunRecord,
  CodexProbeTargetSpec,
  CodexTargetDegradationSummary,
} from '@/types';
import { isPanelLiteRuntime } from './codexFormatters';

export interface UseCodexSingleProbeOptions {
  managerServiceBase: string;
  managementKey?: string;
  onProbeCompleted?: (run: CodexProbeRunRecord) => void | Promise<void>;
}

export interface UseCodexSingleProbeResult {
  previewOpen: boolean;
  previewLoading: boolean;
  previewSubmitting: boolean;
  previewError: string;
  previewData: CodexProbeBudgetPreviewResponse | null;
  pendingTarget: CodexProbeTargetSpec | null;
  reportOpen: boolean;
  reportRun: CodexProbeRunRecord | null;
  reportRunId: string | null;
  startSingleProbe: (target: CodexProbeTargetSpec) => Promise<void>;
  confirmSingleProbe: (previewId: string) => Promise<void>;
  closePreview: () => void;
  openReportForSummary: (
    summary: CodexTargetDegradationSummary | null,
    targetSpec?: CodexProbeTargetSpec
  ) => void;
  openReportForRun: (run: CodexProbeRunRecord, targetSpec?: CodexProbeTargetSpec) => void;
  closeReport: () => void;
  reprobeCurrentReportTarget: (() => void) | undefined;
}

export function useCodexSingleProbe({
  managerServiceBase,
  managementKey: managementKeyProp,
  onProbeCompleted,
}: UseCodexSingleProbeOptions): UseCodexSingleProbeResult {
  const { t } = useTranslation();
  const storeManagementKey = useAuthStore((state) => state?.managementKey ?? '');
  const managementKey = managementKeyProp ?? storeManagementKey;
  const showNotification = useNotificationStore((state) => state?.showNotification);

  const [previewOpen, setPreviewOpen] = useState(false);
  const [previewLoading, setPreviewLoading] = useState(false);
  const [previewSubmitting, setPreviewSubmitting] = useState(false);
  const [previewError, setPreviewError] = useState('');
  const [previewData, setPreviewData] = useState<CodexProbeBudgetPreviewResponse | null>(null);
  const [pendingTarget, setPendingTarget] = useState<CodexProbeTargetSpec | null>(null);

  const [reportOpen, setReportOpen] = useState(false);
  const [reportRun, setReportRun] = useState<CodexProbeRunRecord | null>(null);
  const [reportRunId, setReportRunId] = useState<string | null>(null);
  const [reportTargetSpec, setReportTargetSpec] = useState<CodexProbeTargetSpec | null>(null);

  const startSingleProbe = useCallback(
    async (target: CodexProbeTargetSpec) => {
      if (isPanelLiteRuntime() || !managerServiceBase || !managementKey) return;
      setPendingTarget(target);
      setPreviewOpen(true);
      setPreviewLoading(true);
      setPreviewError('');
      setPreviewData(null);

      try {
        const preview = await extensionsApi.previewCodexProbeBudget(
          managerServiceBase,
          managementKey,
          [target]
        );
        setPreviewData(preview);
      } catch (err: unknown) {
        setPreviewError(
          err instanceof Error
            ? err.message
            : t('codex_ext.probe_preview_failed', { defaultValue: '预算预览计算失败' })
        );
      } finally {
        setPreviewLoading(false);
      }
    },
    [managementKey, managerServiceBase, t]
  );

  const confirmSingleProbe = useCallback(
    async (previewId: string) => {
      if (!pendingTarget || !managerServiceBase || !managementKey || isPanelLiteRuntime()) return;
      setPreviewSubmitting(true);
      setPreviewError('');

      try {
        const res = await extensionsApi.runCodexSingleProbe(managerServiceBase, managementKey, {
          target: pendingTarget,
          trigger_source: 'manual',
          preview_id: previewId,
        });
        setPreviewOpen(false);
        if (res.item) {
          setReportRun(res.item);
          setReportRunId(res.item.run_id);
          setReportTargetSpec(pendingTarget);
          setReportOpen(true);
          await onProbeCompleted?.(res.item);
        }
        showNotification?.(
          t('codex_ext.probe_run_completed', { defaultValue: '双探针诊断已完成' }),
          'success'
        );
      } catch (err: unknown) {
        const message =
          err instanceof Error
            ? err.message
            : t('codex_ext.probe_run_failed', { defaultValue: '双探针执行失败' });
        setPreviewError(message);
        showNotification?.(message, 'error');
      } finally {
        setPreviewSubmitting(false);
      }
    },
    [managementKey, managerServiceBase, onProbeCompleted, pendingTarget, showNotification, t]
  );

  const closePreview = useCallback(() => {
    if (previewSubmitting) return;
    setPreviewOpen(false);
    setPreviewError('');
  }, [previewSubmitting]);

  const openReportForSummary = useCallback(
    (summary: CodexTargetDegradationSummary | null, targetSpec?: CodexProbeTargetSpec) => {
      if (!summary) return;
      setReportRun(null);
      setReportRunId(summary.latest_run_id ?? null);
      setReportTargetSpec(
        targetSpec ?? {
          target_kind:
            summary.target_kind === 'provider' || summary.target_kind === 'key'
              ? summary.target_kind
              : 'auth',
          target_id: summary.target_id,
          binding_rev: summary.binding_rev,
          display_name: summary.display_name,
          model: summary.model,
        }
      );
      setReportOpen(true);
    },
    []
  );

  const openReportForRun = useCallback(
    (run: CodexProbeRunRecord, targetSpec?: CodexProbeTargetSpec) => {
      setReportRun(run);
      setReportRunId(run.run_id);
      setReportTargetSpec(
        targetSpec ?? {
          target_kind:
            run.target_kind === 'provider' || run.target_kind === 'key'
              ? run.target_kind
              : 'auth',
          target_id: run.target_id,
          binding_rev: run.binding_rev,
          display_name: run.display_name,
          model: run.model,
          audio_capable: run.audio_capable,
        }
      );
      setReportOpen(true);
    },
    []
  );

  const closeReport = useCallback(() => {
    setReportOpen(false);
  }, []);

  const reprobeCurrentReportTarget = reportTargetSpec
    ? () => {
        setReportOpen(false);
        void startSingleProbe(reportTargetSpec);
      }
    : undefined;

  return {
    previewOpen,
    previewLoading,
    previewSubmitting,
    previewError,
    previewData,
    pendingTarget,
    reportOpen,
    reportRun,
    reportRunId,
    startSingleProbe,
    confirmSingleProbe,
    closePreview,
    openReportForSummary,
    openReportForRun,
    closeReport,
    reprobeCurrentReportTarget,
  };
}
