// 职责: 将兼容订阅载荷适配为现有供应商额度行，并定位明确的重置账户。
// 关联文件:
//   frontend/src/features/system/data/quotas.ts
//   frontend/src/components/use-quota-reset.ts
// 注意事项:
//   公开账户 ref、订阅目标和真实 channelID 分离；多订阅不得默认选择首项。
import type { ProviderQuotaChannel, ProviderQuotaReset } from './quotas';

type SubscriptionObservation = {
  name: string;
  status: 'available' | 'warning' | 'exhausted' | 'unknown';
  ready: boolean;
  nextResetAt: string | null;
  quotaData: Record<string, unknown>;
};

export function parseQuotaSubscriptions(
  quotaData: unknown,
  channelID: string,
  parseProvider: (observation: SubscriptionObservation) => ProviderQuotaChannel,
): ProviderQuotaChannel[] {
  if (typeof quotaData !== 'object' || quotaData === null) return [];
  const raw = (quotaData as { _subscriptions?: unknown })._subscriptions;
  if (!Array.isArray(raw)) return [];
  return raw.flatMap((entry) => {
    if (typeof entry !== 'object' || entry === null || Array.isArray(entry)) return [];
    const row = entry as Record<string, unknown>;
    if (typeof row.id !== 'string' || !row.id || typeof row.quotaData !== 'object' || row.quotaData === null || Array.isArray(row.quotaData)) return [];
    const status = row.status;
    const parsed = parseProvider({
      name: typeof row.name === 'string' && row.name ? row.name : row.id,
      status: status === 'available' || status === 'warning' || status === 'exhausted' ? status : 'unknown',
      ready: row.ready === true,
      nextResetAt: typeof row.nextResetAt === 'string' ? row.nextResetAt : null,
      quotaData: row.quotaData as Record<string, unknown>,
    });
    return [{ ...parsed, id: `${channelID}:${row.id}`, channelID, subscriptionID: row.id,
      accountRef: typeof row.ref === 'string' ? row.ref : undefined,
      disabled: row.disabled === true, quotaDisabled: row.quotaDisabled === true }];
  });
}

export function getSubscriptionResetQuota(channel: ProviderQuotaChannel, subscriptionID?: string): ProviderQuotaChannel | undefined {
  if (channel.subscriptions?.length) {
    if (subscriptionID) return channel.subscriptions.find((row) => row.subscriptionID === subscriptionID);
    return channel.subscriptions.length === 1 ? channel.subscriptions[0] : undefined;
  }
  return !subscriptionID || subscriptionID === channel.subscriptionID ? channel : undefined;
}

export function isSubscriptionResetCreditCurrent(reset: ProviderQuotaReset): boolean {
  return !reset.expiresAt || Date.parse(reset.expiresAt) > Date.now();
}

export function canAttemptSubscriptionReset(channel: ProviderQuotaChannel): boolean {
  return (channel.subscriptions?.length ? channel.subscriptions : [channel]).some((entry) => {
    const resets = entry.quotaStatus.quotaData?._resets;
    return resets?.supported === true && (Boolean(resets.error) || resets.resets.some(isSubscriptionResetCreditCurrent));
  });
}
