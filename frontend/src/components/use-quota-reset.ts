// 职责: 管理 Codex 订阅与 credit 的明确选择、重置请求和防重状态。
// 关联文件:
//   frontend/src/components/quota-badges.tsx
//   frontend/src/features/system/data/quotas.ts
//   frontend/src/features/system/data/quota-subscriptions.ts
//   frontend/src/locales/en.json
//   frontend/src/locales/zh.json
// 注意事项:
//   真实 channelID 独立于展示 ID；pending 由 QueryClient 持有，跨父子入口和重挂载共享。
import { useState } from 'react';
import { useIsMutating, useMutation, useQueryClient, type MutationFilters } from '@tanstack/react-query';
import { useTranslation } from 'react-i18next';
import { toast } from 'sonner';
import { checkProviderQuotas, resetChannelQuotaNow, type ProviderQuotaChannel, type ProviderQuotaResetTarget } from '@/features/system/data/quotas';
import { canAttemptSubscriptionReset, getSubscriptionResetQuota, isSubscriptionResetCreditCurrent } from '@/features/system/data/quota-subscriptions';

export function useQuotaReset(channel: ProviderQuotaChannel) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const channelID = channel.channelID ?? channel.id;
  const mutationKey = ['codex-quota-reset', channelID];
  const pendingFor = (subscriptionID?: string, exactSubscription = false): MutationFilters => ({
    mutationKey,
    predicate: (mutation) => !exactSubscription ||
      (mutation.state.variables as ProviderQuotaResetTarget | undefined)?.subscriptionID === subscriptionID,
  });
  const rowPending = pendingFor(channel.subscriptionID, channel.subscriptionID !== undefined);
  const isResetting = useIsMutating(rowPending) > 0;
  const [resetDialogOpen, setResetDialogOpen] = useState(false);
  const [resetSubscriptionID, setResetSubscriptionID] = useState<string | undefined>(undefined);
  const [resetID, setResetID] = useState<string | undefined>(undefined);
  const resetQuota = getSubscriptionResetQuota(channel, resetSubscriptionID);
  const resetCredits = (resetQuota?.quotaStatus.quotaData?._resets?.resets ?? []).filter(isSubscriptionResetCreditCurrent);
  const canAttemptReset = canAttemptSubscriptionReset(channel);
  const resetMutation = useMutation({
    mutationKey,
    retry: false,
    gcTime: 0,
    mutationFn: async (target: ProviderQuotaResetTarget) => {
      await resetChannelQuotaNow(channelID, target);
      toast.success(t('quota.codex.resetSuccess'));
      // A collection/refetch failure after a successful reset is not a reset failure.
      await checkProviderQuotas().catch(() => undefined);
      await queryClient.invalidateQueries({ queryKey: ['provider-quotas'] }).catch(() => undefined);
    },
  });

  const handleResetCodexQuota = async (target: ProviderQuotaResetTarget = {}) => {
    if (channel.type !== 'codex') return;
    const quota = getSubscriptionResetQuota(channel, target.subscriptionID ?? channel.subscriptionID);
    if (!quota) return;
    // Query's mutation state changes synchronously before mutateAsync yields, so
    // another row or a second call in this event cannot redeem the same account.
    if (queryClient.isMutating(pendingFor(quota.subscriptionID, true))) return;
    try {
      await resetMutation.mutateAsync({ ...target, subscriptionID: quota.subscriptionID });
    } catch (err) {
      toast.error(t('quota.codex.resetError'), { description: err instanceof Error ? err.message : String(err) });
    }
  };

  const handleResetCodexQuotaClick = () => {
    if (queryClient.isMutating(rowPending)) return;
    setResetSubscriptionID(channel.subscriptionID);
    setResetID(undefined);
    if ((channel.subscriptions?.length ?? 0) > 1 || resetCredits.length > 0) {
      setResetDialogOpen(true);
      return;
    }
    void handleResetCodexQuota({ subscriptionID: channel.subscriptionID });
  };

  return { isResetting, resetDialogOpen, setResetDialogOpen, resetSubscriptionID, setResetSubscriptionID,
    resetID, setResetID, resetQuota, resetCredits, canAttemptReset, handleResetCodexQuota, handleResetCodexQuotaClick };
}
